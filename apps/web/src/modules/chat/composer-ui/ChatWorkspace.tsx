import { useLayoutEffect, useState } from 'react'
import { ComputerIcon } from '@memohai/icon/ui'
import { Input, MenuLabel, MenuSeparator, Spinner, cn, useIsMobileViewport } from '@memohai/ui'
import { ChevronUp, Folder, Unplug } from 'lucide-react'
import { currentTenant, type ChatSession } from '@/data/chat/chatHistory'
import { validWorkingDirectory, type useChatTurn } from '@/data/chat/chatTurn'
import {
  useBoundWorkspace, useChatWorkspaces, useRemoteDirectory, workspaceStatus, type Workspace,
} from '@/data/chat/workspaces.queries'
import { useMessages, type Messages } from '@/infra/i18n'
import { useChatPicker } from '@/shared/routing/mobile-layer'
import { toastApiError } from '@/shared/feedback/toast-error'
import { ComposerTool, ToolItem } from './ComposerMenu'
import { getDraftParts, updateDraft, useDraftParts, type DraftWorkspace } from '../composer/useComposerDrafts'

type WorkspaceItemStatus = ReturnType<typeof workspaceStatus>

function shortId(id: string) {
  return id.length > 14 ? `${id.slice(0, 6)}…${id.slice(-5)}` : id
}

function statusLabel(status: WorkspaceItemStatus, m: Messages) {
  switch (status) {
    case 'online': return m.workspaces_statusOnline()
    case 'offline': return m.workspaces_statusOffline()
    case 'disabled': return m.workspaces_statusDisabled()
    default: return m.workspaces_statusUnknown()
  }
}

// Keep revocations across remounts until the registration is confirmed again.
// A late result must not change a new choice, even for the same workspace ID.
function setDraftInvalid(key: string, draft: DraftWorkspace, invalid: boolean) {
  if (!!draft.invalid !== invalid && getDraftParts(key).workspace === draft) {
    updateDraft(key, { workspace: { ...draft, invalid } })
  }
}

// Conversation is keyed by user, team and conversation ID. Never persist a machine
// or a local path as a preference for the next draft.
export function useChatWorkspace(session: ChatSession, turn: ReturnType<typeof useChatTurn>, pickerDisabled: boolean) {
  const m = useMessages()
  const draftKey = JSON.stringify([session.tenantId, session.userId, session.conversationId])
  const { files, workspace: draft } = useDraftParts(draftKey)
  const mobile = useIsMobileViewport()
  const [open, setOpen] = useChatPicker('chat-workspace', mobile)
  const saved = turn.history.data
  const settings = saved ?? turn.live?.target
  const pending = !settings && !session.resume ? draft : undefined
  const source = settings ?? pending?.binding
  const binding = source?.workspaceId
    ? { workspaceId: source.workspaceId, workingDirectory: source.workingDirectory || '.' }
    : undefined
  const details = useBoundWorkspace(session, binding?.workspaceId)
  const bound = details.data ?? pending?.workspace
  const unavailable = details.unavailable
  const invalid = !!binding && (unavailable || !!pending?.invalid)
  useLayoutEffect(() => {
    if (draft && session.resume) updateDraft(draftKey, { workspace: undefined })
    else if (pending && (unavailable || details.confirmed)) setDraftInvalid(draftKey, pending, unavailable)
  }, [draftKey, draft, session.resume, unavailable, details.confirmed, pending])
  const disabled = pickerDisabled || saved?.protocol === 'acp' || (session.resume && !saved) || (!!saved && !turn.canConfigure)
  // The list is also the negative evidence for a revoked binding, so it is read on every open.
  const [pageToken, setPageToken] = useState('')
  if (!open && pageToken) setPageToken('')
  const list = useChatWorkspaces(session, pageToken, binding?.workspaceId, { enabled: open })
  const items = list.data?.items ?? []
  const listed = items.find(item => item.id === binding?.workspaceId)
  const rows: readonly Workspace[] = bound && !pageToken && !listed && !pending?.invalid && !unavailable ? [bound, ...items] : items
  function statusOf(item: Workspace): WorkspaceItemStatus {
    return unavailable && item.id === binding?.workspaceId ? 'disabled' : workspaceStatus(item)
  }
  const name = binding && (bound?.name || shortId(binding.workspaceId))
  const label = binding ? `${name} · ${binding.workingDirectory}` : m.chat_control_workspace()

  function clearDraftWorkspace() {
    if (pending && getDraftParts(draftKey).workspace === pending) updateDraft(draftKey, { workspace: undefined })
  }

  async function apply(next?: DraftWorkspace) {
    if (disabled || !currentTenant(session)) return
    if (saved) {
      // Like model changes, config is submitted only while idle. A lost receipt
      // is watched by the turn, never retried from the menu.
      const admitted = await turn.submitControl({
        case: 'config', value: next ? { ...next.binding, resume: false } : { clearWorkspace: true, resume: false },
      }, error => toastApiError(error, m.chat_workspace_failed()))
      if (admitted === undefined) return
    } else {
      updateDraft(draftKey, { workspace: next })
    }
    setOpen(false)
  }

  function select(item: Workspace) {
    if (disabled || statusOf(item) === 'disabled') return
    // Keep the directory already chosen for this machine.
    const workingDirectory = item.id === binding?.workspaceId ? binding.workingDirectory : '.'
    void apply({ binding: { workspaceId: item.id, workingDirectory }, workspace: item })
  }

  function selectDirectory(path: string) {
    if (!binding || !bound || !validWorkingDirectory(path)) return
    void apply({ binding: { workspaceId: binding.workspaceId, workingDirectory: path }, workspace: bound })
  }

  const canChangeDirectory = !!binding && !!bound && !invalid

  return {
    draftKey,
    draft: pending?.binding,
    invalid,
    checking: details.checking,
    notice: invalid && <p role="alert">{m.chat_workspace_unavailable()}</p>,
    canSubmit() {
      return !invalid && (saved || getDraftParts(draftKey).workspace === pending) && details.canSubmit()
    },
    clearDraftWorkspace,
    // Switching slots can restore a workspace without text or files. Only an
    // edit that removes the last content clears the current selection.
    editDraft(text: string) {
      if (turn.draft && !text && !files.length) clearDraftWorkspace()
      turn.setDraft(text)
    },
    trigger: (
      <div data-composer-workspace className="min-w-0" title={disabled ? m.chat_workspace_locked() : label}>
        <ComposerTool
          label={m.chat_control_workspace()}
          value={binding ? label : undefined}
          title={disabled ? m.chat_workspace_locked() : label}
          icon={<ComputerIcon size={mobile ? 18 : 16} strokeWidth={1.7} aria-hidden className={cn('shrink-0', invalid && 'text-danger')} />}
          open={open}
          disabled={disabled}
          onOpenChange={setOpen}
          width="w-[260px]"
          className={cn('max-w-[min(220px,100%)]', invalid && 'text-danger')}
        >
          {!mobile && <MenuLabel>{m.chat_workspace_choose()}</MenuLabel>}
          {list.isError ? (
            <ToolItem onClick={() => void list.refetch()}>{m.common_retry()}</ToolItem>
          ) : list.isPending ? (
            <ToolItem disabled icon={<Spinner size="xs" />}>{m.common_loading()}</ToolItem>
          ) : rows.length === 0 ? (
            <ToolItem disabled>{m.chat_workspace_empty()}</ToolItem>
          ) : (
            rows.map(item => {
              const status = statusOf(item)
              return (
                <ToolItem
                  key={item.id}
                  checked={item.id === binding?.workspaceId}
                  disabled={disabled || status === 'disabled'}
                  trailing={statusLabel(status, m)}
                  onClick={() => select(item)}
                >
                  <span className="truncate">{item.name || shortId(item.id)}</span>
                </ToolItem>
              )
            })
          )}
          {list.data?.prevPageToken && (
            <ToolItem closeOnClick={false} onClick={() => setPageToken(list.data.prevPageToken)}>{m.workspaces_pagePrevious()}</ToolItem>
          )}
          {list.data?.nextPageToken && (
            <ToolItem closeOnClick={false} onClick={() => setPageToken(list.data.nextPageToken)}>{m.workspaces_pageNext()}</ToolItem>
          )}
          {/* Browsing is only needed while the menu is open; the popup outlives `open` during its exit. */}
          {open && canChangeDirectory && (
            <>
              <MenuSeparator />
              <DirectoryItems
                session={session}
                workspace={bound}
                path={binding!.workingDirectory}
                disabled={disabled}
                onSelect={selectDirectory}
              />
            </>
          )}
          {binding && (
            <>
              <MenuSeparator />
              <ToolItem icon={<Unplug size={14} className="text-danger" />} disabled={disabled} onClick={() => void apply()}>
                <span className="text-danger">{m.chat_workspace_unbind()}</span>
              </ToolItem>
            </>
          )}
        </ComposerTool>
      </div>
    ),
  }
}

// Sub-directories of the bound machine, browsed only while the menu is open.
function DirectoryItems({ session, workspace, path, disabled, onSelect }: {
  session: ChatSession
  workspace: Workspace
  path: string
  disabled: boolean
  onSelect: (path: string) => void
}) {
  const m = useMessages()
  const { browse, offline, unsupported } = useRemoteDirectory(session, workspace, path)
  const { entries = [], parentPath, truncated } = browse.data ?? {}
  const [manual, setManual] = useState('')
  const manualValid = validWorkingDirectory(manual)
  return (
    <>
      <MenuLabel>
        <span className="block truncate font-mono" dir="ltr" title={path}>{m.chat_workspace_directory()} · {path}</span>
      </MenuLabel>
      {offline || unsupported ? (
        <ToolItem disabled>{offline ? m.chat_workspace_browseOffline() : m.chat_workspace_browseNoFiles()}</ToolItem>
      ) : browse.isPending ? (
        <ToolItem disabled icon={<Spinner size="xs" />}>{m.common_loading()}</ToolItem>
      ) : browse.isError ? (
        <ToolItem disabled>{m.chat_workspace_browseFailed()}</ToolItem>
      ) : (
        <>
          {parentPath && (
            <ToolItem icon={<ChevronUp size={14} />} disabled={disabled} onClick={() => onSelect(parentPath)}>
              <span className="font-mono" dir="ltr">..</span>
              <span className="text-ink-3">{m.chat_workspace_parentDir()}</span>
            </ToolItem>
          )}
          {entries.map(entry => (
            <ToolItem key={entry.path} icon={<Folder size={14} />} disabled={disabled} onClick={() => onSelect(entry.path)}>
              <span className="truncate font-mono" dir="ltr">{entry.name}</span>
            </ToolItem>
          ))}
          {!entries.length && <ToolItem disabled>{m.chat_workspace_noSubdirs()}</ToolItem>}
          {truncated && <ToolItem disabled>{m.chat_workspace_browseTruncated()}</ToolItem>}
        </>
      )}
      <div className="px-2 py-1">
        <Input
          dir="ltr"
          autoComplete="off"
          spellCheck={false}
          placeholder={m.chat_workspace_directory()}
          aria-label={m.chat_workspace_directory()}
          value={manual}
          disabled={disabled}
          invalid={!!manual && !manualValid}
          onChange={event => setManual(event.target.value)}
          onKeyDown={(event) => {
            if (event.key !== 'Enter' || !manualValid || disabled) return
            event.preventDefault()
            onSelect(manual)
          }}
        />
      </div>
    </>
  )
}
