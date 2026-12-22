import { useState } from 'react'
import { Button, Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, Input, SettingsRow, SettingsSection, Switch, TargetScope } from '@memohai/ui'
import { toast } from 'sonner'
import { useUserManagement, type UserAccount } from '@/data'
import { useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'

export function UsersPage() {
  const m = useMessages()
  const { accounts, change, actor, allowed } = useUserManagement()
  const [dialog, setDialog] = useState<'create' | UserAccount | null>(null)
  const [filter, setFilter] = useState('')
  const [active, setActive] = useState(true)
  const [admin, setAdmin] = useState(false)
  if (!allowed) return null
  const needle = filter.trim().toLowerCase()
  const rows = accounts.data?.filter(item => [item.username, item.email, item.display_name].some(value => value?.toLowerCase().includes(needle)))
  const pending = change.isPending

  async function submit(input: Parameters<typeof change.mutateAsync>[0]) {
    if (pending) return
    try {
      await change.mutateAsync(input)
      setDialog(null)
      toast.success(input.action === 'create' ? m.people_createSuccess() : input.action === 'remove' ? m.people_removeSuccess() : input.active ? m.people_enableSuccess() : m.people_disableSuccess())
    } catch (error) {
      toastApiError(error, input.action === 'create' ? m.people_createFailed() : input.action === 'remove' ? m.people_removeFailed() : m.people_statusUpdateFailed())
    } finally {
      change.reset()
    }
  }

  function create(form: HTMLFormElement) {
    const data = new FormData(form)
    const username = String(data.get('username') ?? '').trim()
    const password = String(data.get('password') ?? '')
    if (!username) return toast.error(m.people_usernameRequired())
    if (!password.trim() || password !== data.get('confirm')) return toast.error(m.settings_passwordNotMatch())
    void submit({ action: 'create', body: {
      username, password, role: admin ? 'admin' : 'member', is_active: active,
      email: String(data.get('email') ?? '').trim() || undefined,
      display_name: String(data.get('display_name') ?? '').trim() || undefined,
    } })
  }

  return (
    <TargetScope prefix="settings.users">
      <div className="flex flex-col gap-4">
        <div className="flex items-center gap-3">
          <Input type="search" aria-label={m.common_search()} placeholder={m.common_search()} value={filter} onChange={event => setFilter(event.target.value)} />
          <Button disabled={pending} onClick={() => { setAdmin(false); setActive(true); setDialog('create') }}>{m.people_newMember()}</Button>
        </div>
        <SettingsSection target="list" title={m.people_members()}>
          {accounts.isPending && <SettingsRow>{m.common_loading()}</SettingsRow>}
          {accounts.isError && <SettingsRow><Button onClick={() => void accounts.refetch()}>{m.common_retry()}</Button></SettingsRow>}
          {rows?.length === 0 && <SettingsRow>{m.people_empty()}</SettingsRow>}
          {rows?.map(user => {
            const name = user.display_name || user.username || user.id || ''
            const self = actor?.id === user.id
            const role = user.role === 'admin' ? 'admin' : 'member'
            return (
              <SettingsRow key={user.id}>
                <div className="flex w-full min-w-0 items-center gap-3">
                  <div className="min-w-0 flex-1">
                    <p className="truncate text-sm font-medium">{name}{self && ` (${m.people_you()})`}</p>
                    <p className="truncate text-xs text-ink-secondary">{[user.username, user.email, role === 'admin' ? m.people_roles_admin() : m.people_roles_member()].filter(Boolean).join(' · ')}</p>
                    <p className="text-xs text-ink-secondary">{m.people_lastLogin()}: {user.last_login_at && !user.last_login_at.startsWith('0001-') ? new Date(user.last_login_at).toLocaleString() : m.people_never()}</p>
                  </div>
                  {!self && user.id && <>
                    <Switch checked={Boolean(user.is_active)} disabled={pending} aria-label={m.people_toggleStatus({ name })} onCheckedChange={value => void submit({ action: 'status', id: user.id!, role, active: value })} />
                    <Button variant="ghost" disabled={pending} aria-label={m.people_removeMemberFor({ name })} onClick={() => setDialog(user)}>{m.people_removeMember()}</Button>
                  </>}
                </div>
              </SettingsRow>
            )
          })}
        </SettingsSection>
      </div>
      <Dialog open={dialog !== null} onOpenChange={open => { if (!open && !pending) setDialog(null) }}>
        <DialogContent size="md">
          {dialog === 'create' ? (
            <form className="grid gap-4" onSubmit={event => { event.preventDefault(); create(event.currentTarget) }}>
              <DialogHeader><DialogTitle>{m.people_newMember()}</DialogTitle></DialogHeader>
              <Input name="username" autoComplete="off" required aria-label={m.auth_username()} placeholder={m.auth_username()} />
              <Input name="display_name" aria-label={m.settings_displayName()} placeholder={m.people_displayNamePlaceholder()} />
              <Input name="email" type="email" aria-label={m.people_email()} placeholder={m.people_email()} />
              <Input name="password" type="password" autoComplete="new-password" required aria-label={m.auth_password()} placeholder={m.auth_password()} />
              <Input name="confirm" type="password" autoComplete="new-password" required aria-label={m.settings_confirmPassword()} placeholder={m.settings_confirmPassword()} />
              <label className="flex justify-between">{m.people_roles_admin()}<Switch checked={admin} onCheckedChange={setAdmin} /></label>
              <label className="flex justify-between">{m.people_activeOnCreateHint()}<Switch checked={active} onCheckedChange={setActive} /></label>
              <DialogFooter>
                <Button type="button" variant="secondary" disabled={pending} onClick={() => setDialog(null)}>{m.common_cancel()}</Button>
                <Button type="submit" disabled={pending}>{m.common_create()}</Button>
              </DialogFooter>
            </form>
          ) : dialog && <>
            <DialogHeader>
              <DialogTitle>{m.people_removeMemberFor({ name: dialog.display_name || dialog.username || '' })}</DialogTitle>
              <DialogDescription>{m.oss_removeMemberWarning()}</DialogDescription>
            </DialogHeader>
            <DialogFooter>
              <Button variant="secondary" disabled={pending} onClick={() => setDialog(null)}>{m.common_cancel()}</Button>
              <Button disabled={pending || !dialog.id} onClick={() => void submit({ action: 'remove', id: dialog.id! })}>{m.people_removeMember()}</Button>
            </DialogFooter>
          </>}
        </DialogContent>
      </Dialog>
    </TargetScope>
  )
}
