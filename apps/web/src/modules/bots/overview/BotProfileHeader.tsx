import { useRef, useState } from 'react'
import { Link2, Pencil } from 'lucide-react'
import {
  AvatarCustomizer,
  Button,
  CalloutBanner,
  EmptyState,
  InlineInput,
  Popover,
  PopoverContent,
  PopoverTrigger,
  Skeleton,
  Spinner,
  StatusDot,
  useIsMobileViewport,
  Tooltip,
  cn,
  type AvatarController,
  type BotAvatarConfig,
} from '@memohai/ui'
import { useQueryClient, type QueryClient } from '@tanstack/react-query'
import {
  apiErrorStatus,
  botKeys,
  toBotSummary,
  useBotQuery,
  useCurrentTeamId,
  useUpdateBotMutation,
  type BotDetailResult,
  type BotsBot,
  type BotsListResult,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import {
  BotAvatar,
  buildAvatarCustomizerLabels,
  readBotAvatarConfig,
  resolveBotAvatar,
  withBotAvatarMetadata,
  withoutBotAvatarMetadata,
  type BotAvatarInput,
} from '@/shared/bot-avatar'
import { AvatarEditDialog } from '@/shared/avatar-editor'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { useTheme } from '@/shared/theme'
import { BotChecksPanel } from './BotChecksPanel'
import { canManageBotPermissions, resolveBotStatusMeta } from './overview-helpers'

export type BotProfileHeaderBot = BotsBot

export interface BotProfileHeaderProps {
  readonly botId: string
  readonly bot?: BotProfileHeaderBot | null
  readonly teamId?: string
  readonly canManage?: boolean
  readonly botError?: unknown
  readonly botLoading?: boolean
  readonly onRetryBot?: () => void
  readonly className?: string
}

type AvatarDraft =
  | { readonly kind: 'custom'; readonly config: BotAvatarConfig }
  | { readonly kind: 'reset'; readonly config: BotAvatarConfig }
  | null

function patchBotAvatarCache(
  queryClient: QueryClient,
  teamId: string,
  botId: string,
  patch: { readonly avatar_url: string; readonly metadata: Record<string, unknown> },
) {
  if (!teamId.trim()) return
  queryClient.setQueryData<BotDetailResult>(botKeys.detail(teamId, botId), (prev) =>
    prev ? { ...prev, ...patch } : prev,
  )
  queryClient.setQueryData<BotsListResult>(botKeys.list(teamId), (prev) => {
    if (!prev?.items) return prev
    let changed = false
    const nextItems = prev.items.map((item) => {
      if (item.id !== botId) return item
      changed = true
      return { ...item, ...patch }
    })
    return changed ? { ...prev, items: nextItems } : prev
  })
}

async function runSerializedAvatarSave(params: {
  readonly mutate: () => Promise<unknown>
  readonly onSettledSuccess: () => void
  readonly onLatestError: (error: unknown) => void
  readonly onFinally: () => void
}): Promise<void> {
  try {
    await params.mutate()
    params.onSettledSuccess()
  } catch (error) {
    params.onLatestError(error)
  } finally {
    params.onFinally()
  }
}

export function BotProfileHeader({
  botId,
  bot,
  teamId,
  canManage,
  botError,
  botLoading,
  onRetryBot,
  className,
}: BotProfileHeaderProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const { isDark } = useTheme()
  const queryClient = useQueryClient()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? activeTeamId

  const [prevBotId, setPrevBotId] = useState(botId)
  const [editingName, setEditingName] = useState(false)
  const [editingAvatar, setEditingAvatar] = useState(false)
  const [avatarDialogOpen, setAvatarDialogOpen] = useState(false)
  const [checksOpen, setChecksOpen] = useState(false)
  const [avatarDraft, setAvatarDraft] = useState<AvatarDraft>(null)
  if (botId !== prevBotId) {
    setPrevBotId(botId)
    setEditingName(false)
    setEditingAvatar(false)
    setAvatarDialogOpen(false)
    setAvatarDraft(null)
  }

  const heroRef = useRef<AvatarController>(null)
  const saveChainRef = useRef<Promise<void>>(Promise.resolve())
  const latestSaveSeqRef = useRef(0)
  const inFlightCountRef = useRef(0)
  const chainMetadataRef = useRef<Record<string, unknown> | undefined>(undefined)
  const latestTargetCacheRef = useRef<{
    readonly avatar_url: string
    readonly metadata: Record<string, unknown>
  } | null>(null)

  // Shares the TanStack Query cache entry with BotSettingsView (zero duplicate fetches)
  // so 404/load-error states are always available even when callers only pass `bot`.
  const botQuery = useBotQuery(botId, { teamId })
  const resolvedBot = bot ?? botQuery.data
  const effectiveError = botError ?? (botQuery.isError ? botQuery.error : undefined)
  const isBotMissing = !resolvedBot && apiErrorStatus(effectiveError) === 404
  const isBotLoadFailed = !resolvedBot && Boolean(effectiveError) && !isBotMissing

  const effectiveCanManage = canManage ?? canManageBotPermissions(resolvedBot?.current_user_permissions)

  const updateBot = useUpdateBotMutation()

  const botSummary = resolvedBot ? toBotSummary(resolvedBot) : null
  const isBotLoading = !resolvedBot && (botLoading ?? botQuery.isPending)
  const displayName = botSummary?.name || m.bots_tabs_overview()
  const statusMeta = resolveBotStatusMeta(resolvedBot, m)
  const serverAvatarConfig = readBotAvatarConfig(resolvedBot?.metadata)
  const effectiveAvatarConfig = avatarDraft?.config ?? resolveBotAvatar(resolvedBot, displayName)
  const hasAvatarOverride =
    avatarDraft !== null
      ? avatarDraft.kind === 'custom'
      : Boolean(serverAvatarConfig || resolvedBot?.avatar_url?.trim())

  const previewBot: BotAvatarInput = avatarDraft
    ? {
        ...(botSummary ?? { id: botId, name: displayName }),
        avatarUrl: undefined,
        avatar_url: undefined,
        metadata:
          avatarDraft.kind === 'custom'
            ? withBotAvatarMetadata(resolvedBot?.metadata, avatarDraft.config)
            : withoutBotAvatarMetadata(resolvedBot?.metadata),
      }
    : (botSummary ?? { id: botId, name: displayName })

  const avatarLabels = buildAvatarCustomizerLabels(m)

  async function handleCommitName(nextName: string) {
    setEditingName(false)
    const trimmed = nextName.trim()
    if (!trimmed || trimmed === displayName) return
    try {
      await updateBot.mutateAsync({
        botId,
        teamId,
        body: {
          display_name: trimmed,
        },
      })
    } catch (error) {
      toastApiError(error, m.bots_renameFailed())
    }
  }

  function queueAvatarMetadataSave(nextConfig: BotAvatarConfig | null) {
    const seq = ++latestSaveSeqRef.current
    const baseMetadata = inFlightCountRef.current > 0 ? chainMetadataRef.current : resolvedBot?.metadata
    const nextMetadata = nextConfig
      ? withBotAvatarMetadata(baseMetadata, nextConfig)
      : withoutBotAvatarMetadata(baseMetadata)
    chainMetadataRef.current = nextMetadata
    const targetCache = { avatar_url: '', metadata: nextMetadata }
    latestTargetCacheRef.current = targetCache
    inFlightCountRef.current += 1

    patchBotAvatarCache(queryClient, resolvedTeamId, botId, targetCache)

    saveChainRef.current = saveChainRef.current
      .catch(() => undefined)
      .then(() =>
        runSerializedAvatarSave({
          mutate: () =>
            updateBot.mutateAsync({
              botId,
              teamId,
              body: targetCache,
            }),
          onSettledSuccess: () => {
            if (latestSaveSeqRef.current === seq) {
              latestTargetCacheRef.current = null
              setAvatarDraft(null)
            } else if (latestTargetCacheRef.current) {
              patchBotAvatarCache(queryClient, resolvedTeamId, botId, latestTargetCacheRef.current)
            }
          },
          onLatestError: (error) => {
            if (latestSaveSeqRef.current === seq) {
              latestTargetCacheRef.current = null
              setAvatarDraft(null)
              if (resolvedTeamId.trim()) {
                void queryClient.invalidateQueries({ queryKey: botKeys.list(resolvedTeamId) })
                void queryClient.invalidateQueries({
                  queryKey: botKeys.detail(resolvedTeamId, botId),
                })
              }
              toastApiError(error, m.bots_avatarUpdateFailed())
            }
          },
          onFinally: () => {
            inFlightCountRef.current = Math.max(0, inFlightCountRef.current - 1)
            if (inFlightCountRef.current === 0) {
              chainMetadataRef.current = undefined
            }
          },
        }),
      )
  }

  function handleAvatarTraitChange(patch: Partial<BotAvatarConfig>) {
    const nextConfig: BotAvatarConfig = { ...effectiveAvatarConfig, ...patch }
    setAvatarDraft({ kind: 'custom', config: nextConfig })
    queueAvatarMetadataSave(nextConfig)
  }

  function handleResetAvatar() {
    const resetMetadata = withoutBotAvatarMetadata(resolvedBot?.metadata)
    const deterministicDefault = resolveBotAvatar(
      {
        id: botId,
        name: resolvedBot?.name ?? displayName,
        display_name: displayName,
        metadata: resetMetadata,
      },
      displayName,
    )
    setAvatarDraft({ kind: 'reset', config: deterministicDefault })
    queueAvatarMetadataSave(null)
  }

  async function handleConfirmAvatar(nextUrl: string): Promise<boolean> {
    try {
      await updateBot.mutateAsync({
        botId,
        teamId,
        body: {
          avatar_url: nextUrl,
        },
      })
      setAvatarDraft(null)
      return true
    } catch (error) {
      toastApiError(error, m.bots_avatarUpdateFailed())
      return false
    }
  }

  if (isBotMissing) {
    return (
      <header className={cn('py-4', className)}>
        <EmptyState title={m.bots_notFound()} description={m.bots_notFoundDescription()} />
      </header>
    )
  }

  if (isBotLoadFailed) {
    const errView = formatLocalizedApiError(effectiveError, m.common_loadFailed(), { m })
    return (
      <header className={cn('py-2', className)}>
        <CalloutBanner
          tone="danger"
          title={m.common_loadFailed()}
          description={errView.message}
          details={<ErrorCorrelation error={effectiveError} compact />}
          action={
            <Button
              type="button"
              variant="secondary"
              size="sm"
              onClick={() => {
                if (onRetryBot) {
                  onRetryBot()
                } else {
                  void botQuery.refetch()
                }
              }}
            >
              {m.common_retry()}
            </Button>
          }
        />
      </header>
    )
  }

  const canEditProfile = Boolean(resolvedBot) && effectiveCanManage && !statusMeta.isPending

  return (
    <header className={className}>
      <div
        data-gaze-zone
        className="flex min-w-0 items-center gap-1 md:flex-col md:gap-1.5"
      >
        {isBotLoading ? (
          <div className="grid size-12 shrink-0 place-items-center md:size-16">
            <Skeleton className="size-12 rounded-full" />
          </div>
        ) : canEditProfile ? (
          <Popover open={editingAvatar} onOpenChange={setEditingAvatar}>
            <PopoverTrigger
              render={
                <button
                  type="button"
                  aria-label={m.bots_editAvatar()}
                  className="group relative grid size-12 shrink-0 place-items-center md:size-16 rounded-full outline-none focus-visible:ring-2 focus-visible:ring-accent"
                />
              }
            >
              <BotAvatar ref={heroRef} bot={previewBot} size={isMobile ? 48 : 64} />
              <span
                className={cn(
                  'pointer-events-none absolute inset-0 grid place-items-center rounded-full bg-page/55 text-ink backdrop-blur-[1px] transition-opacity duration-150',
                  editingAvatar
                    ? 'opacity-0'
                    : 'opacity-0 group-hover:opacity-100 group-focus-visible:opacity-100',
                )}
              >
                <Pencil size={16} strokeWidth={1.85} aria-hidden="true" />
              </span>
            </PopoverTrigger>
            <PopoverContent
              side="bottom"
              align={isMobile ? 'start' : 'center'}
              sideOffset={10}
              collisionPadding={12}
              width="w-[308px] max-w-[calc(100vw-24px)]"
              className="p-3.5 text-left"
            >
              <AvatarCustomizer
                compact
                value={effectiveAvatarConfig}
                onChange={handleAvatarTraitChange}
                isDark={isDark}
                labels={avatarLabels}
                trailing={
                  <div className="flex items-center gap-2">
                    <button
                      type="button"
                      disabled={!hasAvatarOverride}
                      onClick={handleResetAvatar}
                      className={cn(
                        'text-[12px] outline-none transition-colors',
                        hasAvatarOverride
                          ? 'text-ink-3 hover:text-ink focus-visible:text-ink'
                          : 'pointer-events-none text-ink-3/35',
                      )}
                    >
                      {m.v15_avatar_reset()}
                    </button>
                    <button
                      type="button"
                      onClick={() => setEditingAvatar(false)}
                      className="text-[12px] font-medium text-ink outline-none hover:opacity-80 focus-visible:underline"
                    >
                      {m.v15_avatar_done()}
                    </button>
                  </div>
                }
              />
              <div className="mt-2.5 flex items-center justify-end border-t border-line pt-2.5">
                <button
                  type="button"
                  onClick={() => {
                    setEditingAvatar(false)
                    setAvatarDialogOpen(true)
                  }}
                  className="inline-flex items-center gap-1.5 text-[12px] text-ink-3 outline-none hover:text-ink focus-visible:text-ink"
                >
                  <Link2 size={12.5} strokeWidth={1.75} aria-hidden="true" />
                  <span>{m.v15_avatar_imageUrl()}</span>
                </button>
              </div>
            </PopoverContent>
          </Popover>
        ) : (
          <div className="grid size-12 shrink-0 place-items-center md:size-16">
            <BotAvatar ref={heroRef} bot={previewBot} size={isMobile ? 48 : 64} />
          </div>
        )}

        <div className="min-w-0 max-w-full flex-1">
          <div className="flex min-w-0 max-w-full md:justify-center">
            {isBotLoading ? (
              <Skeleton className="h-[28px] w-32 rounded-lg" />
            ) : editingName && canEditProfile ? (
              <InlineInput
                defaultValue={displayName}
                autoSize
                size={1}
                aria-label={m.bots_displayName()}
                wrapperClassName="max-w-full px-2"
                className="h-6 text-left text-[17px] leading-6 font-semibold tracking-tight max-md:h-10 md:text-center"
                onCommit={(next) => {
                  void handleCommitName(next)
                }}
                onCancel={() => setEditingName(false)}
              />
            ) : canEditProfile ? (
              <Tooltip
                label={m.common_rename()}
                render={
                  <button
                    type="button"
                    disabled={updateBot.isPending}
                    onClick={() => setEditingName(true)}
                    className="max-w-full truncate rounded-lg px-2 text-[17px] leading-6 font-semibold tracking-tight text-ink outline-none hover:bg-hover focus-visible:bg-hover max-md:min-h-10"
                  >
                    {displayName}
                  </button>
                }
              />
            ) : (
              <h2 className="max-w-full truncate px-2 text-[17px] leading-6 font-semibold tracking-tight text-ink">
                {displayName}
              </h2>
            )}
          </div>

          {resolvedBot && (
            <div className="flex min-w-0 items-center md:justify-center">
              {statusMeta.hasIssue ? (
                <Tooltip
                  label={statusMeta.issueTitle}
                  render={
                    <button
                      type="button"
                      onClick={() => setChecksOpen(true)}
                      className="inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-[12px] text-danger outline-none hover:bg-danger/10 focus-visible:ring-2 focus-visible:ring-accent max-md:min-h-9 max-md:py-1.5 max-md:text-[13px]"
                    >
                      <StatusDot status="danger" size="xs" />
                      <span>{statusMeta.statusLabel}</span>
                    </button>
                  }
                />
              ) : (
                <span className="inline-flex items-center gap-1.5 px-2 py-0.5 text-[12px] text-ink-3">
                  {statusMeta.isPending ? (
                    <Spinner size="xs" />
                  ) : (
                    <StatusDot status={statusMeta.dotStatus} size="xs" />
                  )}
                  <span className={cn(statusMeta.isFailed && 'text-danger')}>{statusMeta.statusLabel}</span>
                </span>
              )}
            </div>
          )}
        </div>
      </div>

      <AvatarEditDialog
        open={avatarDialogOpen}
        onOpenChange={setAvatarDialogOpen}
        value={resolvedBot?.avatar_url ?? ''}
        fallback={displayName}
        title={m.bots_editAvatar()}
        description={m.bots_editAvatarDescription()}
        placeholder={m.bots_avatarUrlPlaceholder()}
        renderPreview={(draftUrl) => (
          <BotAvatar
            bot={{
              id: botId,
              name: displayName,
              avatarUrl: draftUrl || undefined,
              metadata: resolvedBot?.metadata,
            }}
            size={56}
          />
        )}
        onConfirm={handleConfirmAvatar}
        disabled={updateBot.isPending}
      />

      <BotChecksPanel botId={botId} teamId={teamId} open={checksOpen} onOpenChange={setChecksOpen} />
    </header>
  )
}
