import { useLayoutEffect, useRef, useState, type ReactNode, type KeyboardEvent } from 'react'
import { ArrowUp, Square } from 'lucide-react'
import { toast } from 'sonner'
import { droppedChatFiles, useComposerAttachments } from '../composer/useComposerAttachments'
import { updateDraft, useDraftParts } from '../composer/useComposerDrafts'
import { AttachmentStrip } from './AttachmentStrip'
import { PendingChatActions } from './PendingChatActions'
import { PlusMenu } from './PlusMenu'
import { Button, Spinner, Textarea, cn, composerSurfaceClass, touchFeedback, useIsMobileViewport } from '@memohai/ui'
import type { ChatSession } from '@/data/chat/chatHistory'
import type { useChatTurn } from '@/data/chat/chatTurn'
import { useMessages } from '@/infra/i18n'
import type { ChatMessage } from '@memohai/core/chat-engine'
import { useUserPreferences } from '@/data'
import { useChatWorkspace } from './ChatWorkspace'
import { useChatModelSelection } from './useChatModelSelection'
import { playSendButtonSpring, useSendFlight } from '../transcript/send-flight'
import { ConversationUsageRing } from './ComposerContextRow'
import { ModelSelector } from './ModelSelector'
import { hasVisiblePortalledOverlay, useComposerFocusController } from '../composer/useComposerFocusController'
import './composer.css'
import { SlashCommandPopover, buildSlashCommandItems, extractSlashQuery, filterSlashCommandItems, type SlashCommandItem } from './SlashCommandPopover'

function ComposerHeight({ scope, children, className }: { scope: string; children: ReactNode; className: string }) {
  const contentRef = useRef<HTMLDivElement>(null)
  useLayoutEffect(() => {
    const content = contentRef.current
    const container = content?.parentElement
    if (!content || !container || typeof ResizeObserver === 'undefined' || !container.animate) return
    const reduced = window.matchMedia('(prefers-reduced-motion: reduce)')
    const stage = content.closest('[data-chat-stage]')
    let stageHeight = stage?.clientHeight
    let height = content.offsetHeight
    container.style.height = `${height}px`
    let motion: Animation | undefined
    const observer = new ResizeObserver(() => {
      const next = content.offsetHeight
      const resized = stageHeight !== stage?.clientHeight
      stageHeight = stage?.clientHeight
      if (next === height) return
      const from = container.offsetHeight
      height = next
      container.style.height = `${next}px`
      motion?.cancel()
      // Keyboard motion belongs to the viewport, not a second height animation.
      if (resized || reduced.matches || from === next) return
      motion = container.animate(
        [{ height: `${from}px` }, { height: `${next}px` }],
        { duration: 230, easing: 'cubic-bezier(0.25, 0.1, 0.25, 1)' },
      )
    })
    observer.observe(content)
    return () => {
      observer.disconnect()
      motion?.cancel()
      container.style.removeProperty('height')
    }
  }, [scope])

  return (
    <div className="content-end overflow-clip">
      <div ref={contentRef} className={className}>{children}</div>
    </div>
  )
}

export function ConversationComposer({ session, turn, welcome, messages, onNewSession }: {
  onNewSession: () => void
  messages: readonly ChatMessage[]
  session: ChatSession
  turn: ReturnType<typeof useChatTurn>
  welcome: boolean
}) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const cardRef = useRef<HTMLDivElement>(null)
  const textareaRef = useRef<HTMLTextAreaElement>(null)
  const { isImeComposing } = useComposerFocusController({ textareaRef })
  useLayoutEffect(() => {
    const editor = textareaRef.current
    if (!editor || isMobile || cardRef.current?.closest('[inert]') || hasVisiblePortalledOverlay()) return
    editor.focus({ preventScroll: true })
  }, [isMobile, session.conversationId, welcome])
  const modelSelection = useChatModelSelection(session, turn)
  const { activeModel, sendTarget, disabled: modelDisabled } = modelSelection
  const workspace = useChatWorkspace(session, turn, modelDisabled)
  const saved = turn.history.data
  const sendFlight = useSendFlight()
  const sendBtnRef = useRef<HTMLButtonElement>(null)
  const { composerSendKey } = useUserPreferences()
  const usage = saved?.latestUsage
  const ring = usage && (
    <ConversationUsageRing
      contextWindow={Number(usage.contextWindowTokens ?? 0)}
      usedTokens={Number(usage.totalTokens ?? usage.inputTokens ?? 0)}
    />
  )
  const { draft } = turn
  const draftKey = session.conversationId
  const picker = useRef<HTMLInputElement>(null)
  const filesKey = workspace.draftKey
  const files = useComposerAttachments(filesKey)
  const parts = useDraftParts(filesKey)
  const hasFiles = files.attachments.length > 0
  const canRestore = !!turn.recoverable
  function switchDraft() {
    const [next, ...remaining] = parts.saved
    if (!next || turn.busy) return
    if (draft || hasFiles || parts.workspace) remaining.push({ text: draft, files: parts.files, workspace: parts.workspace })
    turn.resetUpload()
    turn.setDraft(next.text)
    updateDraft(filesKey, { files: next.files, saved: remaining, workspace: next.workspace })
  }
  function addFiles(incoming: File[]) {
    if (turn.upload.isPending || !incoming.length) return
    if (files.attachments.length + incoming.length > 8 || incoming.some(file => file.size > 4 * 1024 * 1024)) {
      toast.error(m.chat_media_limits())
      return
    }
    turn.resetUpload()
    files.addFiles(incoming)
  }
  const inputPlaceholder = m.chat_inputPlaceholder()
  const openModels = useRef<() => void>(null)
  const [dismissed, setDismissed] = useState(false)
  const [slashIndex, setSlashIndex] = useState(0)
  const slashQuery = hasFiles ? null : extractSlashQuery(draft)
  const commands = [
    ...buildSlashCommandItems({
      modelName: activeModel?.displayName ?? '', m,
    }),
    ...(saved ? [{
      id: 'quick:compact',
      name: 'compact',
      label: '/compact',
      description: m.runtime_codex_commands_compact_description(),
      insertText: '/compact',
    }] : []),
  ]
  const slashOpen = !dismissed && slashQuery !== null
  const slashItems = slashOpen ? filterSlashCommandItems(commands, slashQuery) : []
  const activeIndex = slashItems.length ? (slashIndex + slashItems.length) % slashItems.length : 0
  const command = !hasFiles && commands.find(item => item.label === draft.trim().toLowerCase().replace(/^\/models$/, '/model'))
  function commandDisabled(name: string) {
    return name === 'model' ? modelDisabled : name === 'compact' && (!!turn.stop || turn.busy)
  }
  function selectCommand(item: SlashCommandItem) {
    if (commandDisabled(item.name)) return
    setDismissed(false)
    setSlashIndex(0)
    workspace.editDraft(item.name === 'help' ? '/' : '')
    if (item.name === 'model') openModels.current?.()
    else if (item.name === 'compact') void turn.submitControl({ case: 'compact', value: { resume: false } })
    else if (item.name !== 'help' && session.resume) onNewSession()
    textareaRef.current?.focus()
  }
  const noContent = !draft.trim() && !hasFiles
  const showStopPrimary = !!turn.stop && !command && !turn.upload.isPending && (turn.busy || noContent || !activeModel)
  const primaryLabel = showStopPrimary ? m.v15_chat_stopGenerating() : m.chat_send()
  const primaryButtonDisabled = showStopPrimary ? turn.stopping : command
    ? commandDisabled(command.name)
    : turn.busy || noContent || !activeModel || workspace.invalid || workspace.checking
  function activatePrimary() {
    if (primaryButtonDisabled) return
    if (showStopPrimary) turn.stop?.()
    else if (command) selectCommand(command)
    else if (sendTarget) {
      sendFlight?.capture({
        scopeKey: session.conversationId,
        textarea: textareaRef.current,
        composer: cardRef.current,
        wasDraft: welcome,
        previousMessageIds: new Set(messages.map(item => item.id)),
      })
      playSendButtonSpring(sendBtnRef.current)
      const target = workspace.draft ? { ...sendTarget, ...workspace.draft } : sendTarget
      void turn.send(target, files.attachments.map(item => item.file), workspace.canSubmit, () => {
        workspace.clearDraftWorkspace()
        if (hasFiles) files.clearSubmittedDraft()
      }).then(result => {
        if (result === 'interrupted') toast.error(m.chat_uploadSessionChanged())
      })
    }
  }
  function handleKeyDown(event: KeyboardEvent<HTMLTextAreaElement>) {
    if (isImeComposing(event)) return
    if (slashOpen && event.key === 'Escape') {
      event.preventDefault()
      setDismissed(true)
      return
    }
    if (slashItems.length && (event.key === 'ArrowDown' || event.key === 'ArrowUp')) {
      event.preventDefault()
      setSlashIndex(activeIndex + (event.key === 'ArrowDown' ? 1 : -1))
      return
    }
    if (event.shiftKey || event.altKey) return
    if (slashItems.length && (event.key === 'Tab' || event.key === 'Enter')) {
      event.preventDefault()
      if (event.key === 'Tab') workspace.editDraft(slashItems[activeIndex].insertText + ' ')
      else if (!event.repeat) selectCommand(slashItems[activeIndex])
      return
    }
    if (event.key !== 'Enter' || isMobile || (composerSendKey === 'mod-enter' && !event.metaKey && !event.ctrlKey)) return
    event.preventDefault()
    if (!showStopPrimary && !event.repeat) activatePrimary()
  }
  const primaryButtonSize = 'size-[34px] max-md:size-(--phone-hit-target) max-md:border-4 max-md:border-transparent max-md:bg-clip-padding'
  const inputLine = 'px-2 pt-1 pb-2.5 leading-[24px] max-md:py-0'
  const composer = (
    <div data-ime-dock={welcome ? '' : undefined} className={cn('chat-composer relative w-full', welcome && 'max-w-[740px]')}>
      <PendingChatActions turn={turn} />
      <div className="composer-notices">
        {workspace.notice}
        {turn.upload.isError && <p role="alert">{m.bots_files_uploadFailed()}</p>}
        {turn.uploadConflict && !workspace.invalid && <p role="alert">{m.chat_uploadSessionChanged()}</p>}
        {parts.saved.length > 0 && (
          <Button size="sm" variant="secondary" disabled={turn.busy} onClick={switchDraft}>{m.chat_switchDraft()}</Button>
        )}
        {turn.upload.isPending && <p role="status">{m.chat_uploadingAttachments()}</p>}
        {modelSelection.isError && <p role="alert">{m.provider_loadFailed()}</p>}
        {!!(turn.turnError || turn.stopError) && <p role="alert">{m.chat_sendFailed()}</p>}
        {!!turn.controlError && <p role="alert">{turn.controlError === 'dispatch' ? m.chat_sendOutcomeUnknown() : m.chat_modelSwitchFailed()}</p>}
        {canRestore && !turn.turnError && !turn.controlError && <p role="alert">{m.chat_sendOutcomeUnknown()}</p>}
        {turn.unconfirmed && (
          <div role="alert" className="flex flex-wrap items-center gap-2 text-sm text-ink-2">
            <span>{m.chat_acpChangeUnconfirmed()}</span>
            <Button size="sm" variant="secondary" disabled={!saved || saved.turnOpen || !turn.history.isSuccess || turn.history.isFetching} onClick={turn.confirmSettings}>
              {m.common_confirm()}
            </Button>
          </div>
        )}
        {turn.history.isError && messages.length > 0 && (
          <Button size="sm" variant="secondary" loading={turn.history.isFetching} onClick={() => void turn.refresh()}>
            {m.common_loadFailed()} · {m.common_retry()}
          </Button>
        )}
        {canRestore && !draft && !hasFiles && (
          <Button size="sm" variant="secondary" disabled={turn.busy} onClick={() => {
            const restored = turn.restore()
            if (restored) files.addFiles(restored)
          }}>{m.chat_restoreDraft()}</Button>
        )}
      </div>
      <SlashCommandPopover open={slashOpen} items={slashItems} activeIndex={activeIndex}
        onActiveIndexChange={setSlashIndex} onSelect={selectCommand} />
      <div ref={cardRef} data-composer-card="" onDragOver={event => {
        if (event.dataTransfer.types.includes('Files')) event.preventDefault()
      }} onDrop={event => {
        if (!event.dataTransfer.types.includes('Files')) return
        event.preventDefault()
        addFiles(droppedChatFiles(event.dataTransfer))
      }} onMouseDown={event => {
        const target = event.target as HTMLElement
        if (!event.currentTarget.contains(target) || target.closest('button, textarea, input, a, [role="menu"], [role="menuitem"]')) return
        event.preventDefault()
        textareaRef.current?.focus()
      }} className={cn('flex flex-col', composerSurfaceClass(), 'cursor-text p-3 max-md:px-1.5 max-md:py-[5px]')}>
        <AttachmentStrip attachments={files.attachments} previewIndex={files.previewIndex}
          onPreviewChange={files.setPreviewIndex} className="max-h-36 overflow-auto" onRemove={id => {
            if (turn.upload.isPending) return
            turn.resetUpload()
            if (!draft && parts.files.length === 1 && parts.files[0].id === id) workspace.clearDraftWorkspace()
            files.removeAttachment(id)
          }} />
        <ComposerHeight scope={draftKey} className="composer-editor flex items-start max-md:py-2">
              <Textarea
                variant="composer"
                autoResize
                ref={textareaRef}
                rows={1}
                enterKeyHint={isMobile ? 'enter' : 'send'}
                value={draft}
                readOnly={turn.upload.isPending}
                onPaste={event => {
                  if (!event.clipboardData.files.length) return
                  event.preventDefault()
                  addFiles(Array.from(event.clipboardData.files))
                }}
                placeholder={inputPlaceholder}
                aria-label={inputPlaceholder}
                onChange={(event) => {
                  setDismissed(false)
                  setSlashIndex(0)
                  workspace.editDraft(event.target.value)
                }}
                onKeyDown={handleKeyDown}
                className={cn(
                  'flex-1 overflow-y-auto',
                  'min-h-[28px] max-h-[160px] text-[16px] max-md:min-h-[1lh] max-md:max-h-(--composer-text-limit)',
                  inputLine,
                )}
              />
        </ComposerHeight>
        <div className="flex min-w-0 flex-nowrap items-center gap-1">
          <input hidden type="file" ref={picker} multiple
            accept="image/png,image/jpeg,image/gif,image/webp,application/pdf,text/plain,text/markdown,text/csv,application/json,.md,.txt,.csv,.json,.pdf"
            onChange={event => {
              addFiles(Array.from(event.target.files ?? []))
              event.target.value = ''
            }} />
          <div className="flex min-w-0 max-w-[45%] items-center gap-1 max-md:max-w-none max-md:shrink-0 max-md:gap-0">
            <PlusMenu
              anchor={cardRef}
              welcome={welcome}
              workspace={isMobile && workspace.trigger}
              disabled={turn.upload.isPending || files.attachments.length >= 8}
              onPickFiles={() => picker.current?.click()}
            />
            {isMobile ? ring : workspace.trigger}
          </div>
          <div className="flex min-w-0 flex-1 items-center justify-end gap-1">
            <ModelSelector anchor={cardRef} openMenuRef={openModels} selection={modelSelection} disabled={modelDisabled} />
              <button
                {...touchFeedback}
                ref={sendBtnRef}
                type="button"
                disabled={primaryButtonDisabled}
                onClick={activatePrimary}
                aria-label={primaryLabel}
                title={primaryLabel}
                className={cn(
                  'grid shrink-0 place-items-center rounded-full bg-send text-send-ink outline-none hover:bg-action-hover pointer-fine:active:bg-action-press focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-2 focus-visible:ring-offset-composer disabled:pointer-events-none disabled:opacity-40',
                  primaryButtonSize,
                )}
              >
                {showStopPrimary ? (
                  <Square size={12} fill="currentColor" aria-hidden="true" />
                ) : turn.busy ? (
                  <Spinner size="sm" />
                ) : (
                  <ArrowUp
                    size={19}
                    strokeWidth={2.5}
                    aria-hidden="true"
                  />
                )}
              </button>
          </div>
        </div>
      </div>
      {!isMobile && (
        <div data-composer-tools className="flex min-w-0 items-start gap-1 px-1 md:min-h-9">
          {ring}
        </div>
      )}
    </div>
  )
  if (!welcome) return composer
  return (
    <>
      <h1 className="composer-welcome-heading mb-7 text-center text-[23px] font-medium tracking-tight text-ink md:text-[28px]">
        {m.chat_welcome_g7()}
      </h1>
      {composer}
    </>
  )
}
