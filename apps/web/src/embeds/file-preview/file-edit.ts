import type { FileRightPanelTab } from '@memohai/core/sidebar'
import { createContext } from 'react'
import { createStore } from 'zustand/vanilla'
import {
  apiErrorStatus,
  parseMemohError,
  parsePlatformError,
  UserFacingError,
  verifyWorkspaceFileAccess,
} from '@/data'
import { getMessages } from '@/infra/i18n'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'

export interface FileEdit {
  editing: boolean
  draft: string | null
  baseRevision?: string
  computerId?: string
  saving: boolean
  conflict: boolean
  error: string
}

function createFileEdit() {
  return createStore<FileEdit>(() => ({
    editing: false,
    draft: null,
    saving: false,
    conflict: false,
    error: '',
  }))
}

export type FileEditor = ReturnType<typeof createFileEdit>

// A panel tab survives layout switches. Closing it releases the editor without
// retaining the file text in persistent storage or a mounted Monaco instance.
const editors = new WeakMap<FileRightPanelTab, FileEditor>()

export function fileEditorFor(tab: FileRightPanelTab): FileEditor {
  let editor = editors.get(tab)
  if (!editor) {
    editor = createFileEdit()
    editors.set(tab, editor)
  }
  return editor
}

export function isRevisionConflictError(error: unknown): boolean {
  const code = parseMemohError(error)?.code
  if (code === 'workspace_file.revision_conflict' || code === 'workspace.file_revision_conflict'
    || code === 'workspace_file_revision_conflict') return true
  // Older data planes emitted a plain HTTP conflict. A named 409 such as
  // workspace_target.offline is not permission to overwrite the file.
  return (!code || code === 'http.conflict') && !parsePlatformError(error)?.reason && apiErrorStatus(error) === 409
}

export async function saveFileEditorDraft(params: {
  readonly editor: FileEditor
  readonly botId: string
  readonly teamId: string
  readonly scope: string
  readonly path: string
  readonly write: (input: {
    botId: string
    teamId: string
    computerId: string
    body: { path: string; content: string; expectedRevision: string }
  }) => Promise<{ revision: string }>
}): Promise<boolean> {
  const { editor, botId, teamId, scope, path, write } = params
  const state = editor.getState()
  if (state.saving) return false
  if (state.draft === null) return true
  const submittedDraft = state.draft
  const { computerId, baseRevision } = state

  editor.setState({ saving: true, error: '' })
  try {
    if (!computerId || !baseRevision) {
      throw new UserFacingError(getMessages().bots_files_unverifiedRevision())
    }
    await verifyWorkspaceFileAccess(botId, teamId, scope, computerId)
    const { revision } = await write({
      botId,
      teamId,
      computerId,
      body: { path, content: submittedDraft, expectedRevision: baseRevision },
    })
    editor.setState((latest) => {
      const changed = latest.draft !== null && latest.draft !== submittedDraft
      return {
        editing: changed,
        draft: changed ? latest.draft : null,
        baseRevision: revision,
        conflict: false,
        saving: false,
      }
    })
    return true
  } catch (error) {
    const stale = isRevisionConflictError(error)
    editor.setState({
      conflict: stale,
      error: stale ? '' : formatLocalizedApiError(error, getMessages().bots_files_saveFailed()).message,
      saving: false,
    })
    return false
  }
}

export function retainFileEditor(previous: FileRightPanelTab, next: FileRightPanelTab) {
  const editor = editors.get(previous)
  if (editor) editors.set(next, editor)
}

// Other conversations can have independent drafts for the same file.
// An editor pinned to another computer must keep its original path.
export function renameFileTab(tab: FileRightPanelTab, computerId: string, oldPath: string, newPath: string) {
  if (tab.path !== oldPath && !tab.path.startsWith(oldPath + '/')) return tab
  const edit = editors.get(tab)?.getState()
  if (edit?.editing && edit.computerId !== computerId) return tab
  const path = newPath + tab.path.slice(oldPath.length)
  const next = { ...tab, path, title: path.slice(path.lastIndexOf('/') + 1) }
  retainFileEditor(tab, next)
  return next
}

export function hasFileChanges(tab: FileRightPanelTab): boolean {
  return editors.get(tab)?.getState().draft != null
}

// The shell owns the tabs, including those in inactive sessions.
export const FileEditGuard = createContext({
  hasChanges: (_sessionKey?: string): boolean => false,
  hasOpenPath: (_botId: string, _path: string): boolean => false,
  confirmDiscard: (proceed: () => void) => proceed(),
})
