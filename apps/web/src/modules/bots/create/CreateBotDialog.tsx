import {
  Avatar3D,
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  GroupedCard,
  MobileTopBar,
  MobileTopBarButton,
  ScrollArea,
  SettingsRow,
  Spinner,
  cn,
  prefersReducedMotion,
  useIsMobileViewport,
  type BotAvatarConfig,
} from '@memohai/ui'
import { ChevronLeft, Upload, X } from 'lucide-react'
import { useEffect, useLayoutEffect, useRef, useState, type FormEvent, type KeyboardEvent, type RefObject } from 'react'
import {
  useCurrentTeamId,
  useWorkspaceSessionKey,
  type BotDetailResult,
  type BotSummary,
} from '@/data'
import { type Messages, useMessages } from '@/infra/i18n'
import { useMobileBackHandler } from '@/infra/mobile-back-stack'
import { toastApiError } from '@/shared/feedback/toast-error'
import { previewImageUrl } from '@/shared/settings/image-preview'
import { ModelSelect } from '@/shared/model-select'
import { useTheme } from '@/shared/theme'
import { workspaceExtensions } from '@/data/edition-extensions'
import { BotAvatarOptions, BotAvatarTools, BotNameInput, BotPortrait, randomCatName } from './BotIdentityFields'
import { suggestAvatar } from './avatar-suggestions'
import { useCreationModels } from './creation-models'
import { ResumeBotCreation } from './ResumeBotCreation'
import { BotImportDialog } from '../settings/general/BotImportDialog'
import { useBotCreation } from './use-bot-creation'

export type CreatedBot = BotDetailResult

export interface CreateBotDialogProps {
  readonly bots: readonly BotSummary[]
  readonly open: boolean
  readonly usePlatformDefault: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly onCreated?: (bot: CreatedBot) => void
  readonly teamId?: string
}

function clearNameSelection(input: HTMLInputElement | null) {
  if (!input) return
  const end = input.value.length
  input.setSelectionRange(end, end)
  // Chromium can keep painting a blurred input's selection when it becomes disabled.
  const selection = input.ownerDocument.getSelection()
  if (selection?.anchorNode === input.parentElement) selection.removeAllRanges()
  input.blur()
}

function resolveProgressLabel(eventType: string, m: Messages): string | null {
  switch (eventType) {
    case 'bot_created':
      return m.bots_create_line_botCreated()
    case 'pulling':
      return m.bots_create_line_pulling()
    case 'creating':
      return m.bots_create_line_creating()
    case 'restoring':
      return m.bots_create_line_restoring()
    case 'complete':
      return m.bots_create_line_creating()
    default:
      return null
  }
}

interface CreateBotDialogFormProps {
  readonly bots: readonly BotSummary[]
  readonly avatar: BotAvatarConfig
  readonly setAvatar: (next: BotAvatarConfig) => void
  readonly scope: string
  readonly open: boolean
  readonly usePlatformDefault: boolean
  readonly mobile: boolean
  readonly nameInput: RefObject<HTMLInputElement | null>
  readonly onClose: () => void
  readonly onCreated?: (bot: CreatedBot) => void
  readonly teamId?: string
}

function CreateBotDialogForm({
  bots,
  avatar,
  setAvatar,
  scope,
  open,
  usePlatformDefault,
  mobile,
  nameInput,
  onClose,
  onCreated,
  teamId,
}: CreateBotDialogFormProps) {
  const m = useMessages()
  const { isDark } = useTheme()
  const reducedMotion = prefersReducedMotion()

  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? activeTeamId

  const creation = useBotCreation({
    flow: 'dialog',
    scope,
    teamId: resolvedTeamId,
    active: open,
    onSuccess: (bot) => {
      onClose()
      onCreated?.(bot)
    },
  })

  const existingNames = bots.map(bot => bot.name)
  const [step, setStep] = useState<'identity' | 'config'>('identity')
  const [stepHeight, setStepHeight] = useState<number | null>(null)
  const [stepMotionReady, setStepMotionReady] = useState(false)
  const identityPageRef = useRef<HTMLDivElement>(null)
  const configPageRef = useRef<HTMLDivElement>(null)
  const [name, setName] = useState(() => randomCatName(undefined, existingNames))
  const [customizing, setCustomizing] = useState(false)
  const fileInput = useRef<HTMLInputElement>(null)
  const [avatarUrl, setAvatarUrl] = useState<string>()
  const [readingImage, setReadingImage] = useState(false)
  const [selectedModelId, setSelectedModelId] = useState<string | null>(null)
  const { modelsQuery, catalogReady, defaultModelId } = useCreationModels({
    teamId: resolvedTeamId,
    enabled: open && usePlatformDefault && !creation.pending,
    usePlatformDefault,
  })
  const submitting = creation.busy
  const creationOptions = workspaceExtensions().useCreateOptions(resolvedTeamId, open && !creation.pending, submitting)
  useMobileBackHandler(() => {
    setCustomizing(false)
    return true
  }, mobile && open && step === 'identity' && customizing && !creation.pending, 37)
  useMobileBackHandler(() => {
    setStep('identity')
    return true
  }, mobile && open && step === 'config' && !submitting && !creation.pending, 36)

  useLayoutEffect(() => {
    if (!open) clearNameSelection(nameInput.current)
  }, [nameInput, open])

  useLayoutEffect(() => {
    if (!open || creation.pending) return
    const identityEl = identityPageRef.current
    const configEl = configPageRef.current
    const activeEl = step === 'identity' ? identityEl : configEl
    if (!activeEl) return

    const syncHeight = () => {
      const activeH = Math.ceil(activeEl.offsetHeight)
      if (activeH <= 0) return
      let next = activeH
      // Keep Step 1 and Step 2 at a shared height on desktop when their natural
      // heights are close so switching steps slides purely horizontally instead
      // of jogging diagonally inside the vertically centered dialog.
      if (!mobile && !customizing && identityEl && configEl) {
        const otherEl = step === 'identity' ? configEl : identityEl
        const otherH = Math.ceil(otherEl.offsetHeight)
        if (otherH > 0 && Math.abs(activeH - otherH) <= 120) {
          next = Math.max(activeH, otherH)
        }
      }
      setStepHeight((prev) => (prev === next ? prev : next))
    }
    syncHeight()

    if (typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver(syncHeight)
    observer.observe(activeEl)
    if (!mobile && !customizing) {
      const otherEl = step === 'identity' ? configEl : identityEl
      if (otherEl) observer.observe(otherEl)
    }
    return () => observer.disconnect()
  }, [open, creation.pending, step, mobile, customizing])

  useEffect(() => {
    if (!open || creation.pending || stepHeight === null || stepMotionReady) return
    const frame = window.requestAnimationFrame(() => {
      setStepMotionReady(true)
    })
    return () => window.cancelAnimationFrame(frame)
  }, [open, creation.pending, stepHeight, stepMotionReady])

  const statusLabel = creation.applying
    ? m.bots_create_line_applyingSettings()
    : resolveProgressLabel(creation.progress.progress?.phase ?? (creation.progress.bot ? 'bot_created' : ''), m)

  const effectiveModelId = selectedModelId ?? (usePlatformDefault ? defaultModelId : '')
  const modelLoading =
    usePlatformDefault
    && selectedModelId === null
    && (modelsQuery.isPending || (modelsQuery.isFetching && !catalogReady))

  const trimmedName = name.trim()
  const canAdvance = trimmedName.length > 0 && !submitting && !readingImage
  const canSubmit =
    Boolean(scope)
    && trimmedName.length > 0
    && !submitting
    && !readingImage
    && !modelLoading
    && creationOptions.canSubmit

  function handleNameKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if ((event.nativeEvent.isComposing || event.keyCode === 229) && event.key === 'Enter') {
      event.preventDefault()
    }
  }

  function handleAvatarChange(patch: Partial<BotAvatarConfig>) {
    setAvatarUrl(undefined)
    setAvatar({ ...avatar, ...patch })
  }

  async function selectImage(file: File) {
    setReadingImage(true)
    try {
      const url = await previewImageUrl(file, true)
      setAvatarUrl(url)
      setCustomizing(false)
    } catch {
      toastApiError(new Error(m.bots_avatarUpdateFailed()))
    } finally {
      setReadingImage(false)
    }
  }

  function handleCancel() {
    creation.cancel()
    onClose()
  }

  function handleAdvance() {
    if (!canAdvance) return
    clearNameSelection(nameInput.current)
    setCustomizing(false)
    setStep('config')
  }

  function handleBack() {
    if (submitting) return
    setStep('identity')
  }

  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (step === 'identity') {
      handleAdvance()
      return
    }
    if (!canSubmit) return
    clearNameSelection(nameInput.current)
    void creation.start({
      displayName: trimmedName,
      avatar,
      avatarUrl,
      modelId: effectiveModelId,
      ...creationOptions.options,
    })
  }

  if (creation.pending && !submitting) {
    return (
      <div className={mobile ? 'p-5' : undefined}>
        <DialogHeader className="pr-8">
          <DialogTitle>{m.bots_createBot()}</DialogTitle>
        </DialogHeader>
        <ResumeBotCreation creation={creation} />
        {mobile && (
          <Button type="button" variant="secondary" onClick={handleCancel}>
            {m.bots_create_continueLater()}
          </Button>
        )}
      </div>
    )
  }

  const identityFields = (
    <fieldset disabled={submitting || readingImage} className="first-bot flex min-w-0 flex-col gap-4">
      <div className="mx-auto size-28 [@media(max-height:760px)]:size-20">
        {avatarUrl
          ? <img src={avatarUrl} alt={name} className="size-full rounded-full object-cover" />
          : <BotPortrait avatar={avatar} seedKey="new-bot-preview" interactive={!submitting && step === 'identity'} />}
      </div>
      <BotNameInput
        label={m.bots_displayName()}
        existingNames={existingNames}
        ref={nameInput}
        name={name}
        disabled={submitting}
        onChange={setName}
        onKeyDown={handleNameKeyDown}
      />
      <BotAvatarOptions uploaded={Boolean(avatarUrl)} avatar={avatar} onAvatarChange={handleAvatarChange} customizing={customizing} />
      <BotAvatarTools
        customizing={customizing}
        onAvatarChange={handleAvatarChange}
        onRandom={() => handleAvatarChange(suggestAvatar(bots, avatar))}
        onCustomize={() => {
          setAvatarUrl(undefined)
          setCustomizing(true)
        }}
        onPresets={() => setCustomizing(false)}
      >
        <input
          ref={fileInput}
          type="file"
          accept="image/png,image/jpeg,image/webp,image/gif"
          hidden
          onChange={event => {
            const file = event.currentTarget.files?.[0]
            event.currentTarget.value = ''
            if (file) void selectImage(file)
          }}
        />
        <Button type="button" variant="ghost" className="leading-5"
          leadingIcon={<Upload size={16} aria-hidden />}
          onClick={() => fileInput.current?.click()}
        >
          {m.bots_files_upload()}
        </Button>
      </BotAvatarTools>
    </fieldset>
  )

  const configFields = (
    <div className="flex flex-col gap-4">
      <div className="flex items-center gap-3 px-1">
        <div className="size-9 shrink-0">
          {avatarUrl ? (
            <img src={avatarUrl} alt={trimmedName} className="size-full rounded-full object-cover" />
          ) : (
            <Avatar3D
              config={avatar}
              seedKey="new-bot-preview"
              size={36}
              className="size-full"
              isDark={isDark}
              reducedMotion={reducedMotion}
            />
          )}
        </div>
        <span className="min-w-0 truncate text-[15px] font-medium text-ink">
          {trimmedName}
        </span>
      </div>

      {creationOptions.fields}

      <GroupedCard bordered className="@container/settings-card rounded-2xl">
        <SettingsRow
          first
          label={
            usePlatformDefault
              ? m.bots_agent_defaultModel()
              : (
                <>
                  {m.bots_agent_defaultModel()}{' '}
                  <span className="text-[12.5px] font-normal text-ink-3">({m.common_optional()})</span>
                </>
              )
          }
        >
          <ModelSelect
            value={effectiveModelId}
            onValueChange={setSelectedModelId}
            modelType="chat"
            teamId={resolvedTeamId}
            variant="quiet"
            noneLabel={m.bots_overview_modelNone()}
            placeholder={modelLoading ? m.common_loading() : m.bots_overview_modelNone()}
            disabled={submitting || modelLoading}
            aria-label={m.bots_agent_defaultModel()}
            className="max-w-[180px] sm:max-w-[220px]"
          />
        </SettingsRow>
      </GroupedCard>
    </div>
  )

  const fields = (
    <div
      className="t-resize t-page-slide create-bot-steps"
      data-page={step === 'identity' ? '1' : '2'}
      data-ready={stepMotionReady ? 'true' : 'false'}
      style={stepHeight !== null ? { height: stepHeight } : undefined}
    >
      <section
        className="t-page"
        data-page-id="1"
        aria-hidden={step !== 'identity'}
        inert={step !== 'identity'}
        style={stepHeight === null && step === 'identity' ? { position: 'relative' } : undefined}
      >
        <div ref={identityPageRef} className="p-1">
          {identityFields}
        </div>
      </section>
      <section
        className="t-page"
        data-page-id="2"
        aria-hidden={step !== 'config'}
        inert={step !== 'config'}
        style={stepHeight === null && step === 'config' ? { position: 'relative' } : undefined}
      >
        <div ref={configPageRef} className="p-1">
          {configFields}
        </div>
      </section>
    </div>
  )

  if (mobile) {
    const showStepBack = step === 'config' && !submitting
    return (
      <form noValidate onSubmit={handleSubmit} className="flex h-full min-h-0 flex-col bg-modal text-ink">
        <MobileTopBar
          surface="modal"
          leading={
            <MobileTopBarButton
              label={showStepBack ? m.common_back() : m.common_cancel()}
              onClick={showStepBack ? handleBack : handleCancel}
            >
              {showStepBack
                ? <ChevronLeft size={22} strokeWidth={1.85} aria-hidden="true" />
                : <X size={20} strokeWidth={1.85} aria-hidden="true" />}
            </MobileTopBarButton>
          }
          renderTitle={(titleClass) => (
            <DialogTitle className={titleClass}>{m.bots_createBot()}</DialogTitle>
          )}
        />

        <ScrollArea
          overscroll="y"
          className="min-h-0 flex-1"
          viewportClassName="px-4 pt-4 pb-6"
        >
          {fields}
        </ScrollArea>

        <div className="shrink-0 border-t border-line bg-modal px-4 pt-3 pb-[calc(var(--safe-bottom)+12px)]">
          <Button
            type="submit"
            variant="primary"
            size="lg"
            disabled={step === 'identity' ? !canAdvance : !canSubmit}
            loading={step === 'config' && submitting}
            className="h-auto min-h-12 w-full rounded-xl py-2 text-[15.5px] font-medium whitespace-normal"
          >
            {step === 'identity'
              ? m.onboarding_next()
              : (submitting ? (statusLabel || m.bots_createBotSettingUp()) : m.common_create())}
          </Button>
        </div>
      </form>
    )
  }

  return (
    <form noValidate onSubmit={handleSubmit} className="flex min-h-0 flex-1 flex-col">
      <DialogHeader className="pr-8">
        <DialogTitle>{m.bots_createBot()}</DialogTitle>
      </DialogHeader>

      <DialogBody>{fields}</DialogBody>

      <DialogFooter className="@container gap-0">
        <div
          role="status"
          className={cn(
            'overflow-hidden motion-safe:transition-[width] motion-safe:duration-300 motion-safe:ease-[var(--ease-out)]',
            submitting ? 'w-1/2' : 'w-0',
          )}
        >
          <span className={cn(
            'flex w-[50cqw] items-center gap-2 pr-2 text-[13px] text-ink-2 motion-safe:transition-opacity',
            submitting ? 'opacity-100 motion-safe:delay-100' : 'opacity-0',
          )}>
            {submitting && <Spinner size="sm" aria-hidden />}
            {submitting && (statusLabel || m.bots_createBotSettingUp())}
          </span>
        </div>
        <div className="grid flex-1 grid-cols-2 gap-2">
          {step === 'identity' ? (
            <>
              <Button type="button" variant="secondary" size="md" onClick={handleCancel}>
                {m.common_cancel()}
              </Button>
              <Button type="submit" variant="primary" size="md" disabled={!canAdvance}>
                {m.onboarding_next()}
              </Button>
            </>
          ) : (
            <>
              <Button
                type="button"
                variant="secondary"
                size="md"
                onClick={submitting ? handleCancel : handleBack}
              >
                {submitting ? m.common_cancel() : m.common_back()}
              </Button>
              <Button type="submit" variant="primary" size="md" disabled={!canSubmit} aria-busy={submitting}>
                {m.common_create()}
              </Button>
            </>
          )}
        </div>
      </DialogFooter>
    </form>
  )
}

export function CreateBotDialog({
  bots,
  open,
  usePlatformDefault,
  onOpenChange,
  onCreated,
  teamId,
}: CreateBotDialogProps) {
  const isMobile = useIsMobileViewport()
  const nameInput = useRef<HTMLInputElement>(null)
  const scope = useWorkspaceSessionKey()
  const [avatar, setAvatar] = useState(() => suggestAvatar(bots))
  const [openCount, setOpenCount] = useState(0)
  const [wasOpen, setWasOpen] = useState(open)
  const [importing, setImporting] = useState(false)
  const m = useMessages()

  if (open !== wasOpen) {
    setWasOpen(open)
    if (open) {
      setAvatar(suggestAvatar(bots, avatar))
      setOpenCount((count) => count + 1)
    }
  }

  useMobileBackHandler(
    () => {
      if (!open) return false
      onOpenChange(false)
      return true
    },
    isMobile && open,
    35,
  )

  if (importing && open) {
    return <BotImportDialog open teamId={teamId} onOpenChange={setImporting} onImported={bot => {
      setImporting(false)
      onOpenChange(false)
      onCreated?.(bot)
    }} />
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(nextOpen, eventDetails) => {
        if (
          !nextOpen
          && eventDetails?.reason === 'escape-key'
          && typeof document !== 'undefined'
          && document.documentElement.dataset.mobileBackTransientDismiss === 'true'
        ) {
          eventDetails.cancel()
          return
        }
        onOpenChange(nextOpen)
      }}
    >
      <DialogContent
        size="md"
        mobilePresentation="fullscreen"
        initialFocus={isMobile ? false : () => {
          nameInput.current?.select()
          return nameInput.current ?? true
        }}
        showClose={!isMobile}
        data-mobile-back-managed={isMobile ? 'true' : undefined}
        viewportClassName={isMobile ? 'p-0 items-stretch' : undefined}
        className={
          isMobile
            ? 'h-[var(--app-viewport-height,100dvh)] max-h-[var(--app-viewport-height,100dvh)] w-full max-w-none rounded-none border-0 bg-modal p-0 shadow-none'
            : undefined
        }
      >
        {!bots.length && <Button variant="ghost" className="self-start" onClick={() => setImporting(true)}>{m.bots_backup_importTitle()}</Button>}
        <CreateBotDialogForm
          key={scope + openCount}
          bots={bots}
          avatar={avatar}
          setAvatar={setAvatar}
          usePlatformDefault={usePlatformDefault}
          scope={scope}
          open={open}
          mobile={isMobile}
          nameInput={nameInput}
          onClose={() => onOpenChange(false)}
          onCreated={onCreated}
          teamId={teamId}
        />
      </DialogContent>
    </Dialog>
  )
}
