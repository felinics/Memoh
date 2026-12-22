import { useState } from 'react'
import {
  Avatar, Badge, Button, ConfirmPopover, Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle,
  IconButton, Input, MobileTopBarButton, ModalShellTitleAction, SearchInput, SettingsRow, SettingsSection,
  Skeleton, Switch, Table, TableBody, TableCell, TableEmpty, TableHead, TableHeader, TableRow, TargetScope,
  useIsMobileViewport,
} from '@memohai/ui'
import { Plus, Trash2 } from 'lucide-react'
import { formatDateTimeOrNever } from '@/shared/format'
import { toast } from 'sonner'
import { useUserManagement } from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'

export function UsersPage() {
  const m = useMessages()
  const { accounts, change, actor, allowed } = useUserManagement()
  const isMobile = useIsMobileViewport()
  const { locale } = useLocale()
  const [creating, setCreating] = useState(false)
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
      setCreating(false)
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

  const openCreate = () => {
    setAdmin(false)
    setActive(true)
    setCreating(true)
  }
  const members = rows?.map(user => {
    const name = user.display_name || user.username || user.id || ''
    const subtitle = [user.username, user.email].filter(value => value && value !== name).join(' · ')
    const self = actor?.id === user.id
    const id = user.id
    const role = user.role === 'admin' ? 'admin' : 'member'
    const lastLogin = formatDateTimeOrNever(user.last_login_at, { locale, fallback: m.people_never() })
    const identity = (
      <div className="flex min-w-0 flex-1 items-center gap-3 md:max-w-64">
        <Avatar src={user.avatar_url} name={name} size="md" />
        <div className="min-w-0 flex-1">
          <div className="flex min-w-0 items-center gap-1.5">
            <p className="truncate text-[13px] font-medium text-ink max-md:text-[14.5px]">{name}</p>
            {self && <Badge variant="surface" size="xs" className="shrink-0">{m.people_you()}</Badge>}
          </div>
          {subtitle && <p className="mt-0.5 truncate text-[11.5px] text-ink-3 max-md:text-[12px]">{subtitle}</p>}
        </div>
      </div>
    )
    const badge = (
      <Badge variant="surface" size="sm" className="shrink-0">
        {role === 'admin' ? m.people_roles_admin() : m.people_roles_member()}
      </Badge>
    )
    const actions = !self && id && (
      <div className="flex items-center justify-end gap-2">
        <Switch
          checked={Boolean(user.is_active)}
          disabled={pending}
          aria-label={m.people_toggleStatus({ name })}
          onCheckedChange={active => void submit({ action: 'status', id, role, active })}
        />
        <ConfirmPopover
          title={m.people_removeMemberFor({ name })}
          description={m.oss_removeMemberWarning()}
          cancelLabel={m.common_cancel()}
          confirmLabel={m.people_removeMember()}
          destructive
          disabled={pending}
          loading={pending && change.variables?.action === 'remove' && change.variables.id === id}
          onConfirm={() => submit({ action: 'remove', id })}
          trigger={
            <IconButton label={m.people_removeMemberFor({ name })} size="md" quiet disabled={pending} className="max-md:size-9">
              <Trash2 size={15} strokeWidth={1.65} aria-hidden="true" />
            </IconButton>
          }
        />
      </div>
    )
    return isMobile ? (
      <SettingsRow key={id} inset="left-[64px]" className="flex-col items-stretch gap-2.5">
        <div className="flex min-w-0 items-center justify-between gap-3">{identity}{badge}</div>
        <div className="flex items-center justify-between gap-2 pl-12">
          <span className="text-xs text-ink-3">{m.people_lastLogin()}: {lastLogin}</span>
          {actions}
        </div>
      </SettingsRow>
    ) : (
      <TableRow key={id}>
        <TableCell>{identity}</TableCell>
        <TableCell>{badge}</TableCell>
        <TableCell className="text-ink-3">{lastLogin}</TableCell>
        <TableCell align="right">{actions}</TableCell>
      </TableRow>
    )
  })

  return (
    <TargetScope prefix="settings.users">
      <div className="flex flex-col gap-6 max-md:gap-5">
        {isMobile && (
          <ModalShellTitleAction>
            <MobileTopBarButton label={m.people_newMember()} onClick={openCreate} disabled={pending}>
              <Plus size={20} strokeWidth={1.85} aria-hidden="true" />
            </MobileTopBarButton>
          </ModalShellTitleAction>
        )}
        <div className="flex items-center justify-end gap-2">
          <SearchInput className="md:w-44" value={filter} placeholder={m.common_search()} onValueChange={setFilter} />
          {!isMobile && (
            <Button variant="primary" size="sm" leadingIcon={<Plus size={14} strokeWidth={1.6} aria-hidden="true" />} disabled={pending} onClick={openCreate}>
              {m.people_newMember()}
            </Button>
          )}
        </div>
        <SettingsSection target="list" unframed={!isMobile}>
          {accounts.isPending ? (
            <div className="space-y-2 p-3">
              {[0, 1, 2, 3, 4].map(index => <Skeleton key={index} className="h-10 w-full" />)}
            </div>
          ) : accounts.isError ? (
            <SettingsRow><Button onClick={() => void accounts.refetch()}>{m.common_retry()}</Button></SettingsRow>
          ) : isMobile ? (
            members?.length ? members : <SettingsRow>{m.people_empty()}</SettingsRow>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{m.auth_username()}</TableHead>
                  <TableHead>{m.people_role()}</TableHead>
                  <TableHead>{m.people_lastLogin()}</TableHead>
                  <TableHead align="right" className="w-20">{m.common_actions()}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {members?.length ? members : <TableEmpty colSpan={4} title={m.people_empty()} />}
              </TableBody>
            </Table>
          )}
        </SettingsSection>
      </div>
      <Dialog open={creating} onOpenChange={open => { if (!pending) setCreating(open) }}>
        <DialogContent size="md">
          <form className="grid gap-4" onSubmit={event => { event.preventDefault(); create(event.currentTarget) }}>
            <DialogHeader><DialogTitle>{m.people_newMember()}</DialogTitle></DialogHeader>
            <div className="grid gap-2.5">
              <Input name="username" autoComplete="off" required aria-label={m.auth_username()} placeholder={m.auth_username()} />
              <Input name="display_name" aria-label={m.settings_displayName()} placeholder={m.people_displayNamePlaceholder()} />
              <Input name="email" type="email" aria-label={m.people_email()} placeholder={m.people_email()} />
              <Input name="password" type="password" autoComplete="new-password" required aria-label={m.auth_password()} placeholder={m.auth_password()} />
              <Input name="confirm" type="password" autoComplete="new-password" required aria-label={m.settings_confirmPassword()} placeholder={m.settings_confirmPassword()} />
            </div>
            <SettingsSection>
              <SettingsRow label={m.people_roles_admin()}><Switch aria-label={m.people_roles_admin()} checked={admin} onCheckedChange={setAdmin} /></SettingsRow>
              <SettingsRow label={m.people_activeOnCreateHint()}><Switch aria-label={m.people_activeOnCreateHint()} checked={active} onCheckedChange={setActive} /></SettingsRow>
            </SettingsSection>
            <DialogFooter>
              <Button type="button" variant="secondary" disabled={pending} onClick={() => setCreating(false)}>{m.common_cancel()}</Button>
              <Button type="submit" loading={pending}>{m.common_create()}</Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
    </TargetScope>
  )
}
