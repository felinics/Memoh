import { useState } from 'react'
import {
  Button, ConfirmPopover, Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle,
  GroupedCard, IconButton, SearchInput, Select, SettingsRow, Switch, TargetScope,
} from '@memohai/ui'
import { Trash2 } from 'lucide-react'
import {
  type InitialGrant, useAllBotUserAccessCandidatesQuery, useBotUserAccessCandidatesQuery,
  useBotUserAccessQuery, useCurrentUserQuery, useGrantBotUserAccessMutation,
  useRevokeBotUserAccessMutation, useUpdateBotUserAccessMutation,
} from '@/data'
import { BOT_PERMISSION_ORDER, expandBotPermissions, type BotPermission } from '@/data/bots/permissions'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'

interface Member extends InitialGrant {
  id?: string
  name: string
  owner?: boolean
}

export function useBotOptions(_teamId: string, enabled: boolean, submitting: boolean) {
  const m = useMessages()
  const [aclPreset, setPreset] = useState('allow_all')
  const [members, setMembers] = useState<Member[]>([])
  const presets = [
    { value: 'allow_all', label: m.bots_aclPresets_allowAll_title() },
    { value: 'private_only', label: m.bots_aclPresets_privateOnly_title() },
    { value: 'group_only', label: m.bots_aclPresets_groupOnly_title() },
    { value: 'group_and_thread_only', label: m.bots_aclPresets_groupAndThreadOnly_title() },
    { value: 'deny_all', label: m.bots_aclPresets_denyAll_title() },
  ]
  return {
    canSubmit: true,
    options: { aclPreset, grants: members.map(({ subject_type, user_id, permissions }) => ({ subject_type, user_id, permissions })) },
    fields: enabled && (
      <GroupedCard bordered className="rounded-2xl">
        <SettingsRow first label={m.bots_aclPreset()}>
          <Select label={m.bots_aclPreset()} options={presets} value={aclPreset} onValueChange={setPreset} disabled={submitting} />
        </SettingsRow>
        <MemberList members={members} disabled={submitting} onChange={(member, remove) => {
          const others = members.filter(row => row.user_id !== member.user_id)
          setMembers(remove ? others : [...others, member])
        }} />
      </GroupedCard>
    ),
  }
}

export function BotMembers({ botId, teamId }: { botId: string; teamId?: string }) {
  const m = useMessages()
  const query = useBotUserAccessQuery(botId, { teamId })
  const grant = useGrantBotUserAccessMutation()
  const update = useUpdateBotUserAccessMutation()
  const revoke = useRevokeBotUserAccessMutation()
  if (query.isError) return <Button variant="secondary" onClick={() => void query.refetch()}>{m.common_retry()}</Button>
  if (!query.data) return <p className="p-4 text-ink-2">{m.common_loading()}</p>
  const members: Member[] = (query.data.items ?? []).map(row => ({
    id: row.id,
    owner: row.is_owner,
    name: row.user_display_name || row.user_username || row.user_id || m.bots_access_userAccess_everyone(),
    subject_type: row.subject_type === 'everyone' ? 'everyone' : 'user',
    user_id: row.user_id || undefined,
    permissions: expandBotPermissions(row.permissions),
  }))
  return (
    <TargetScope prefix="bot.access">
      <GroupedCard bordered>
        <MemberList botId={botId} members={members} disabled={grant.isPending || update.isPending || revoke.isPending}
          onChange={async ({ id, subject_type, user_id, permissions }, remove) => {
            if (remove && id) await revoke.mutateAsync({ botId, teamId, grantId: id })
            else if (id) await update.mutateAsync({ botId, teamId, grantId: id, body: { permissions } })
            else await grant.mutateAsync({ botId, teamId, body: { subject_type, user_id, permissions } })
          }} />
      </GroupedCard>
    </TargetScope>
  )
}

interface ListProps {
  botId?: string
  members: Member[]
  disabled: boolean
  onChange: (member: Member, remove: boolean) => void | Promise<void>
}

function MemberList({ botId, members, disabled, onChange }: ListProps) {
  const m = useMessages()
  const [open, setOpen] = useState(false)
  const [editing, setEditing] = useState<Member>()
  const [search, setSearch] = useState('')
  const actor = useCurrentUserQuery({ enabled: false })
  const params = { q: search.trim(), limit: 50 }
  const selecting = open && !editing
  const draft = useAllBotUserAccessCandidatesQuery(params, { enabled: selecting && !botId })
  const existing = useBotUserAccessCandidatesQuery(botId ?? '', params, { enabled: selecting && Boolean(botId) })
  const candidates = botId ? existing : draft
  const choices: Member[] = []
  if (!search && !members.some(member => member.subject_type === 'everyone')) {
    choices.push({ name: m.bots_access_userAccess_everyone(), subject_type: 'everyone', permissions: ['chat'] })
  }
  for (const user of candidates.data?.items ?? []) {
    if (!user.id || user.id === actor.data?.id || members.some(member => member.user_id === user.id)) continue
    choices.push({ name: user.display_name && user.username && user.display_name !== user.username
      ? `${user.display_name} (@${user.username})` : user.username || user.display_name || user.id,
      user_id: user.id, subject_type: 'user', permissions: ['chat'] })
  }
  const labels = {
    chat: m.bots_access_userAccess_permissionChat(),
    workspace_read: m.bots_access_userAccess_permissionWorkspaceRead(),
    workspace_write: m.bots_access_userAccess_permissionWorkspaceWrite(),
    workspace_exec: m.bots_access_userAccess_permissionWorkspaceExec(),
    manage: m.bots_access_userAccess_permissionManage(),
  }
  function toggle(member: Member, permission: BotPermission, checked: boolean) {
    const next = new Set(member.permissions)
    if (checked) next.add(permission)
    else {
      next.delete(permission)
      next.delete('manage')
      if (permission === 'workspace_read') next.delete('workspace_write')
    }
    setEditing({ ...member, permissions: expandBotPermissions([...next]) })
  }
  async function submit(member: Member, remove = false) {
    try {
      await onChange(member, remove)
      setOpen(false)
    } catch (error) {
      toastApiError(error)
    }
  }
  return (
    <>
      <SettingsRow first={Boolean(botId)} target={botId ? 'workspace-members' : undefined} label={m.bots_access_userAccess_title()}>
        <Button type="button" variant="secondary" size="sm" disabled={disabled} onClick={() => {
          setEditing(undefined)
          setSearch('')
          setOpen(true)
        }}>{m.common_add()}</Button>
      </SettingsRow>
      {members.map(member => (
        <SettingsRow key={member.user_id ?? 'everyone'} label={member.name}
          description={expandBotPermissions(member.permissions).map(p => labels[p]).join(' · ')}>
          {member.owner ? m.bots_access_userAccess_ownerBadge() : (
            <div className="flex items-center gap-1">
              <Button type="button" size="xs" variant="ghost" disabled={disabled} onClick={() => {
                setEditing(member)
                setOpen(true)
              }}>{m.common_edit()}</Button>
              <ConfirmPopover title={m.bots_access_userAccess_removeConfirm()} description={member.name}
                confirmLabel={m.common_delete()} cancelLabel={m.common_cancel()} destructive disabled={disabled}
                onConfirm={() => submit(member, true)} trigger={
                  <IconButton type="button" label={m.common_delete()} quiet disabled={disabled}><Trash2 size={15} /></IconButton>
                } />
            </div>
          )}
        </SettingsRow>
      ))}
      <Dialog open={open} onOpenChange={value => { if (!disabled) setOpen(value) }}>
        <DialogContent size="md">
          <DialogHeader><DialogTitle>{editing?.name ?? m.bots_access_userAccess_title()}</DialogTitle></DialogHeader>
          {editing ? (
            <>
              {BOT_PERMISSION_ORDER.map(p => (
                <SettingsRow key={p} label={labels[p]}>
                  <Switch aria-label={labels[p]} disabled={disabled} checked={editing.permissions.includes(p)} onCheckedChange={checked => toggle(editing, p, checked)} />
                </SettingsRow>
              ))}
              <DialogFooter>
                <Button type="button" variant="secondary" disabled={disabled} onClick={() => setOpen(false)}>{m.common_cancel()}</Button>
                <Button type="button" disabled={disabled || !editing.permissions.length} onClick={() => void submit(editing)}>{m.common_save()}</Button>
              </DialogFooter>
            </>
          ) : (
            <>
              <SearchInput value={search} onValueChange={setSearch} placeholder={m.bots_access_userAccess_searchMember()} />
              <div className="grid max-h-64 gap-1 overflow-y-auto">
                {choices.map(choice => (
                  <Button type="button" key={choice.user_id ?? 'everyone'} className="justify-start" variant="ghost" onClick={() => setEditing(choice)}>{choice.name}</Button>
                ))}
                {candidates.isError ? <Button type="button" onClick={() => void candidates.refetch()}>{m.common_retry()}</Button>
                  : !choices.length && <span className="text-sm text-ink-2">{candidates.isLoading ? m.common_loading() : m.common_none()}</span>}
              </div>
            </>
          )}
        </DialogContent>
      </Dialog>
    </>
  )
}
