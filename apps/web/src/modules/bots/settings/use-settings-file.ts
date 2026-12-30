import { useEffect, useRef, useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import {
  apiErrorStatus,
  containerKeys,
  currentWorkspaceSessionKey,
  isApiErrorCode,
  prepareWorkspaceWrites,
  UserFacingError,
  useContainerFsReadQuery,
  useCurrentTeamId,
  useFileComputer,
  useWorkspaceSessionKey,
  useWriteContainerFsMutation,
  verifyWorkspaceFileAccess,
} from '@/data'
import { useMessages } from '@/infra/i18n'

interface SettingsDraft {
  owner: string
  computerId: string
  initial: string | undefined
  revision: string | undefined
  content: string
}

// Instructions and Hooks edit real workspace files. Bind a draft to the read
// that started it, even if the settings summary or another tab refreshes.
export function useSettingsFile(botId: string, team: string | undefined, path: string, enabled: boolean) {
  const m = useMessages()
  const client = useQueryClient()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = team ?? activeTeamId
  const scope = useWorkspaceSessionKey()
  const owner = JSON.stringify([scope, teamId, botId, path])
  const [draft, setDraft] = useState<SettingsDraft | null>(null)
  if (draft && draft.owner !== owner) setDraft(null)

  const computer = useFileComputer(botId, teamId, enabled)
  const computerId = draft?.computerId ?? computer.id
  const switched = Boolean(computer.id && computer.id !== computerId)
  const canRead = enabled && !computer.unavailable && Boolean(computer.id) && !switched
  const read = useContainerFsReadQuery(botId, { path }, { enabled: canRead, teamId, computerId })
  const write = useWriteContainerFsMutation()
  const missing = canRead && read.isError && apiErrorStatus(read.error) === 404
    && isApiErrorCode(read.error, 'workspace_file.not_found')
  function readError() {
    if (computer.unavailable) return new UserFacingError(m.chat_computerLookupFailed())
    if (switched) return new UserFacingError(m.bots_files_draftComputerChanged())
    if (read.isSuccess && (read.data?.path !== path || typeof read.data.content !== 'string')) {
      return new UserFacingError(m.bots_files_loadFailed())
    }
    return missing ? null : read.error
  }

  const error = readError()
  const loading = enabled && !error && (!computerId || read.isPending)
  const original = canRead && !missing && !error ? read.data?.content : undefined
  const [saving, setSaving] = useState(false)
  const pending = useRef<AbortController | null>(null)

  useEffect(() => () => pending.current?.abort(), [owner])

  function change(content: string) {
    if (pending.current || (!draft && (error || loading || !canRead))) return
    const base = draft ?? { owner, computerId, initial: original, revision: read.data?.revision }
    setDraft(content === (base.initial ?? '') ? null : { ...base, content })
  }

  function discard() {
    pending.current?.abort()
    setDraft(null)
  }

  async function save(content: string) {
    if (pending.current || (!draft && !missing)) return false
    if (error) throw error
    if (!canRead || loading) throw new UserFacingError(m.chat_computerLookupFailed())
    const job = new AbortController()
    pending.current = job
    setSaving(true)

    async function submit(expectedRevision?: string) {
      job.signal.throwIfAborted()
      if (scope !== currentWorkspaceSessionKey()) return false
      const { revision } = await write.mutateAsync({
        botId, teamId, computerId, body: { path, content, expectedRevision },
      })
      if (job.signal.aborted || scope !== currentWorkspaceSessionKey()) return false
      client.setQueryData(containerKeys.fsRead(teamId, botId, path, computerId), { path, content, revision })
      setDraft(null)
      return true
    }

    try {
      if (draft?.initial !== undefined) {
        if (typeof draft.revision !== 'string' || !draft.revision.trim()) throw new UserFacingError(m.bots_files_unverifiedRevision())
        await verifyWorkspaceFileAccess(botId, teamId, scope, computerId)
        return await submit(draft.revision)
      }

      // The service has no create-only revision. Confirm absence again inside
      // the same path lock used by New File and folder uploads.
      const create = await prepareWorkspaceWrites(botId, teamId, scope, computerId)
      let created = false
      const existing = await create(path, async () => { created = await submit() })
      if (existing) throw new UserFacingError(m.errors_workspace_file_already_exists())
      return created
    } finally {
      pending.current = null
      setSaving(false)
    }
  }

  async function reload() {
    if (saving) return
    if (!computerId || switched || computer.unavailable) {
      await computer.retry()
      return
    }
    const result = await read.refetch()
    if (result.isError) throw result.error
    if (result.data?.path !== path || typeof result.data.content !== 'string') throw new UserFacingError(m.bots_files_loadFailed())
    // A reload only discards the version the user saw when they clicked.
    setDraft(current => current === draft ? null : current)
  }

  return {
    snapshot: { path, scope, computerId, revision: draft ? draft.revision : read.data?.revision },
    value: draft?.content ?? original ?? '',
    original, missing, error, saving, loading,
    dirty: Boolean(draft), fetching: read.isFetching,
    change, discard, save, reload,
  }
}
