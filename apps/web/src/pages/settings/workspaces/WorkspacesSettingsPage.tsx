import {
  isInvalidPageTokenError,
  parseApiError,
  WorkspaceLifecycle,
  WorkspaceOwnerScope,
  type Workspace,
} from '@memoh/api-sdk'
import {
  Badge,
  Button,
  CalloutBanner,
  ConfirmPopover,
  Dialog,
  DialogClose,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  EmptyState,
  IconButton,
  InlineLoadingRow,
  Input,
  MobileTopBarButton,
  ModalShellTitleAction,
  SettingsRow,
  SettingsSection,
  Spinner,
  TargetScope,
  useUiTarget,
} from '@memohai/ui'
import { useQueryClient } from '@tanstack/react-query'
import { Pause, Pencil, Plus, ShieldAlert, Trash2 } from 'lucide-react'
import { useCallback, useLayoutEffect, useState } from 'react'
import { toast } from 'sonner'
import {
  canManageWorkspace,
  useDeleteWorkspaceMutation,
  useDisableWorkspaceMutation,
  useEnableWorkspaceMutation,
  useRenameWorkspaceMutation,
  useWorkspaceSessionKey,
  useWorkspacesListQuery,
  useWorkspaceTenantAccessQuery,
  workspaceConnectionState,
  workspaceKeys,
  type WorkspaceIdentity,
} from '@/data'
import { useMessages, type Messages } from '@/infra/i18n'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { useSettingsPages } from '@/shared/routing'
import { ConnectWorkspaceDialog } from './ConnectWorkspaceDialog'
import { clearPortalHandle, useWorkspaceEnrollment } from './useWorkspaceEnrollment'

function resolveStatusLabel(workspace: Workspace, m: Messages) {
  if (workspace.lifecycle === WorkspaceLifecycle.DISABLED) return m.workspaces_statusDisabled()
  const state = workspaceConnectionState(workspace)
  if (state === 'online') return m.workspaces_statusOnline()
  if (state === 'offline') return m.workspaces_statusOffline()
  return m.workspaces_statusUnknown()
}

export function WorkspacesSettingsPage() {
  const scope = useWorkspaceSessionKey()
  return <WorkspacesAccessGate key={scope} />
}

function WorkspacesAccessGate() {
  const m = useMessages()
  const access = useWorkspaceTenantAccessQuery()
  const [generation, setGeneration] = useState(0)
  useLayoutEffect(() => {
    if (!access.isPending && !access.identity && !access.query.isError) clearPortalHandle()
  }, [access.isPending, access.identity, access.query.isError])
  const { ref, targetProps } = useUiTarget<HTMLDivElement>('settings.workspaces', {
    absolute: true,
  })

  if (access.isPending) {
    return (
      <div ref={ref} {...targetProps} className="flex min-h-[240px] flex-1 items-center justify-center">
        <Spinner size="md" />
      </div>
    )
  }

  if (access.eligible && access.query.isError) {
    const errorView = formatLocalizedApiError(access.query.error, m.common_loadFailed(), { m })
    return (
      <TargetScope prefix="settings.workspaces">
        <div ref={ref} {...targetProps} className="flex flex-col gap-4">
          <CalloutBanner
            tone="danger"
            description={errorView.message}
            action={
              <Button
                size="xs"
                variant="secondary"
                loading={access.query.isFetching}
                onClick={() => void access.query.refetch()}
              >
                {m.common_retry()}
              </Button>
            }
          />
        </div>
      </TargetScope>
    )
  }

  if (!access.identity || !access.canUseWorkspace) {
    return (
      <TargetScope prefix="settings.workspaces">
        <div ref={ref} {...targetProps} className="flex min-h-[240px] flex-1 items-center justify-center">
          <EmptyState
            icon={<ShieldAlert size={26} strokeWidth={1.6} aria-hidden="true" />}
            title={m.workspaces_accessDeniedTitle()}
            description={
              access.eligible
                ? m.workspaces_accessDeniedDescription()
                : m.workspaces_noTeamDescription()
            }
          />
        </div>
      </TargetScope>
    )
  }

  return (
    <TargetScope prefix="settings.workspaces">
      <div ref={ref} {...targetProps}>
        <WorkspacesListContent
          key={`${access.identity.userId}:${access.identity.tenantId}:${access.identity.authVersion}:${generation}`}
          onInvalidated={() => setGeneration((value) => value + 1)}
          identity={access.identity}
          canManageTenant={access.canManageTenant}
          onAccessLost={() => void access.query.refetch()}
        />
      </div>
    </TargetScope>
  )
}

function WorkspacesListContent({
  identity,
  canManageTenant,
  onAccessLost,
  onInvalidated,
}: {
  readonly identity: WorkspaceIdentity
  readonly canManageTenant: boolean
  readonly onAccessLost: () => void
  readonly onInvalidated: () => void
}) {
  const m = useMessages()
  const isMobile = useSettingsPages()
  const queryClient = useQueryClient()

  const [pageToken, setPageToken] = useState('')
  const [connectOpen, setConnectOpen] = useState(false)
  const [renaming, setRenaming] = useState<Workspace | null>(null)
  const [renameValue, setRenameValue] = useState('')

  const listQuery = useWorkspacesListQuery(identity, pageToken)
  const disableMutation = useDisableWorkspaceMutation(identity)
  const enableMutation = useEnableWorkspaceMutation(identity)
  const deleteMutation = useDeleteWorkspaceMutation(identity)

  const invalidateList = useCallback(() => {
    void queryClient.invalidateQueries({
      queryKey: workspaceKeys.listAll(identity.tenantId, identity.userId),
    })
  }, [identity.tenantId, identity.userId, queryClient])

  const renameMutation = useRenameWorkspaceMutation(identity)
  const renameBusy = renameMutation.isPending
  const renameValid = renameValue.trim().length > 0 && renameValue.trim() !== renaming?.name

  const handleAccessLost = useCallback(() => {
    setConnectOpen(false)
    onAccessLost()
  }, [onAccessLost])

  const enrollment = useWorkspaceEnrollment({
    identity, canManageTenant, onInvalidated,
    onRegistered: invalidateList,
    onAccessLost: handleAccessLost,
    onRestore: () => setConnectOpen(true),
  })
  const openConnect = () => {
    enrollment.show()
    setConnectOpen(true)
  }

  async function run(action: 'enable' | 'disable' | 'delete', workspace: Workspace) {
    try {
      if (action === 'enable') {
        await enableMutation.mutateAsync(workspace.id)
        toast.success(m.workspaces_enableDone())
      } else if (action === 'disable') {
        await disableMutation.mutateAsync(workspace.id)
        toast.success(m.workspaces_disableDone())
      } else {
        await deleteMutation.mutateAsync(workspace.id)
        toast.success(m.workspaces_deleteDone())
      }
    } catch (error) {
      toastApiError(error, m.common_requestFailed(), { m })
    }
  }

  const items = listQuery.data?.items ?? []
  const nextPageToken = listQuery.data?.nextPageToken ?? ''
  const prevPageToken = listQuery.data?.prevPageToken ?? ''
  const hasData = Boolean(listQuery.data)
  const invalidPageToken = listQuery.isError && isInvalidPageTokenError(parseApiError(listQuery.error))
  const actionBusy = disableMutation.isPending || enableMutation.isPending || deleteMutation.isPending
  const loadFailed = formatLocalizedApiError(listQuery.error, m.common_loadFailed(), { m }).message

  const observationKey = enrollment.connectionObservation?.online
    && enrollment.connectionObservation.onlineAt !== undefined
    ? `${enrollment.connectionObservation.workspaceId}:${enrollment.connectionObservation.onlineAt}`
    : null
  const [observedLive, setObservedLive] = useState<{
    readonly key: string
    readonly status: 'online' | 'offline' | 'unknown'
  } | null>(null)
  const observedWorkspace = observationKey
    && listQuery.dataUpdatedAt >= (enrollment.connectionObservation?.onlineAt ?? Infinity)
    ? items.find((workspace) => workspace.id === enrollment.connectionObservation?.workspaceId)
    : undefined
  const observedLiveUpdate: 'online' | 'offline' | 'unknown' | null = observedWorkspace
    ? observedWorkspace.lifecycle !== WorkspaceLifecycle.REGISTERED
      ? 'offline'
      : workspaceConnectionState(observedWorkspace)
    : null
  if (!observationKey || !connectOpen) {
    if (observedLive !== null) setObservedLive(null)
  } else if (
    observedLiveUpdate !== null &&
    (observedLive?.key !== observationKey || observedLive.status !== observedLiveUpdate)
  ) {
    setObservedLive({ key: observationKey, status: observedLiveUpdate })
  }
  const dialogLiveStatus: 'online' | 'offline' | 'unknown' =
    observedLiveUpdate ?? (observationKey && observedLive?.key === observationKey ? observedLive.status : 'online')

  return (
    <div className="flex flex-col gap-6">
      <ModalShellTitleAction>
        {isMobile ? (
          <MobileTopBarButton label={m.workspaces_connectButton()} onClick={openConnect}>
            <Plus size={20} strokeWidth={1.85} aria-hidden="true" />
          </MobileTopBarButton>
        ) : (
          <Button
            type="button"
            variant="primary"
            size="sm"
            leadingIcon={<Plus size={14} strokeWidth={1.75} aria-hidden="true" />}
            onClick={openConnect}
          >
            {m.workspaces_connectButton()}
          </Button>
        )}
      </ModalShellTitleAction>

      {listQuery.isError && hasData && !invalidPageToken && (
        <CalloutBanner
          tone="warning"
          description={loadFailed}
          action={
            <Button size="xs" variant="secondary" loading={listQuery.isFetching} onClick={() => void listQuery.refetch()}>
              {m.common_retry()}
            </Button>
          }
        />
      )}

      <SettingsSection
        footer={
          prevPageToken || nextPageToken ? (
            <div className="flex items-center justify-end gap-2 px-4 py-2.5">
              <Button
                size="xs"
                variant="secondary"
                disabled={!prevPageToken || listQuery.isFetching}
                onClick={() => setPageToken(prevPageToken)}
              >
                {m.workspaces_pagePrevious()}
              </Button>
              <Button
                size="xs"
                variant="secondary"
                disabled={!nextPageToken || listQuery.isFetching}
                onClick={() => setPageToken(nextPageToken)}
              >
                {m.workspaces_pageNext()}
              </Button>
            </div>
          ) : undefined
        }
      >
        {listQuery.isPending && !hasData ? (
          <InlineLoadingRow surface="card-row">{m.common_loading()}</InlineLoadingRow>
        ) : listQuery.isError && (!hasData || invalidPageToken) ? (
          <SettingsRow label={m.common_loadFailed()} description={loadFailed} align="start">
            <Button
              type="button"
              variant="secondary"
              size="xs"
              loading={listQuery.isFetching}
              onClick={() => invalidPageToken && pageToken ? setPageToken('') : void listQuery.refetch()}
            >
              {m.common_retry()}
            </Button>
          </SettingsRow>
        ) : items.length === 0 ? (
          <div className="px-4 py-8 text-center">
            <p className="text-[13.5px] font-medium text-ink">{m.workspaces_emptyTitle()}</p>
            <p className="mx-auto mt-1 max-w-md text-[12.5px] leading-relaxed text-ink-3">{m.workspaces_emptyDescription()}</p>
          </div>
        ) : (
          items.map((workspace) => {
            const statusLabel = resolveStatusLabel(workspace, m)
            const manageable = canManageWorkspace(workspace, identity.userId, canManageTenant)
            const isDisabled = workspace.lifecycle === WorkspaceLifecycle.DISABLED
            const isTenantScoped = workspace.ownerScope === WorkspaceOwnerScope.TENANT
            const removeMessage = m.workspaces_deleteDescription({ name: workspace.name })
            return (
              <SettingsRow key={workspace.id} stack="sm" className="max-md:flex-col max-md:items-stretch max-md:gap-2.5">
                <div className="flex min-w-0 flex-1 flex-wrap items-center gap-2">
                  <span className="truncate text-[14px] font-medium text-ink"><bdi>{workspace.name}</bdi></span>
                  {isTenantScoped && (
                    <Badge variant="surface" size="xs" className="shrink-0">{m.workspaces_scopeTenant()}</Badge>
                  )}
                </div>

                <div className="flex shrink-0 items-center gap-2 max-md:w-full max-md:flex-wrap">
                  <span className="text-[12px] text-ink-3 max-md:mr-auto">{statusLabel}</span>

                  {manageable && isDisabled && (
                    <Button
                      type="button"
                      variant="secondary"
                      size="xs"
                      disabled={actionBusy}
                      onClick={() => void run('enable', workspace)}
                      className="max-md:h-8"
                    >
                      {m.workspaces_enableAction()}
                    </Button>
                  )}

                  {manageable && (
                    <IconButton
                      label={m.workspaces_renameAction()}
                      size="xs"
                      disabled={actionBusy}
                      className="max-md:size-9"
                      onClick={() => {
                        setRenameValue(workspace.name)
                        setRenaming(workspace)
                      }}
                    >
                      <Pencil size={14} strokeWidth={1.65} aria-hidden="true" />
                    </IconButton>
                  )}

                  {manageable && !isDisabled && (
                    <ConfirmPopover
                      title={m.workspaces_disableTitle()}
                      description={m.workspaces_disableDescription()}
                      cancelLabel={m.common_cancel()}
                      confirmLabel={m.workspaces_disableAction()}
                      loading={disableMutation.isPending}
                      disabled={actionBusy}
                      onConfirm={() => run('disable', workspace)}
                      trigger={
                        <IconButton label={m.workspaces_disableAction()} size="xs" disabled={actionBusy} className="max-md:size-9">
                          <Pause size={14} strokeWidth={1.65} aria-hidden="true" />
                        </IconButton>
                      }
                    />
                  )}

                  {manageable && (
                    <ConfirmPopover
                      title={m.workspaces_deleteTitle()}
                      description={removeMessage}
                      cancelLabel={m.common_cancel()}
                      confirmLabel={m.workspaces_deleteAction()}
                      destructive
                      loading={deleteMutation.isPending}
                      disabled={actionBusy}
                      onConfirm={() => run('delete', workspace)}
                      trigger={
                        <IconButton label={m.workspaces_deleteAction()} size="xs" disabled={actionBusy} className="max-md:size-9">
                          <Trash2 size={14} strokeWidth={1.65} aria-hidden="true" />
                        </IconButton>
                      }
                    />
                  )}
                </div>
              </SettingsRow>
            )
          })
        )}
      </SettingsSection>

      <ConnectWorkspaceDialog
        open={connectOpen}
        enrollment={enrollment}
        canManageTenant={canManageTenant}
        liveStatus={dialogLiveStatus}
        onOpenChange={(open) => {
          if (!open) {
            setObservedLive(null)
            enrollment.dismiss()
          }
          setConnectOpen(open)
        }}
      />

      <Dialog
        open={renaming !== null}
        onOpenChange={(next) => {
          if (!next && !renameBusy) setRenaming(null)
        }}
      >
        <DialogContent size="sm" showClose>
          <DialogHeader className="pr-8">
            <DialogTitle>{m.workspaces_renameTitle()}</DialogTitle>
          </DialogHeader>
          <form
            className="mt-4"
            onSubmit={(event) => {
              event.preventDefault()
              if (renaming && renameValid && !renameBusy) {
                renameMutation.mutate({ workspaceId: renaming.id, name: renameValue.trim() }, {
                  onSuccess: () => {
                    toast.success(m.workspaces_renameDone())
                    setRenaming(null)
                  },
                  onError: (error) => toastApiError(error, m.common_requestFailed(), { m }),
                })
              }
            }}
          >
            <Input
              autoFocus
              autoComplete="off"
              aria-label={m.workspaces_renameAction()}
              placeholder={m.workspaces_renamePlaceholder()}
              value={renameValue}
              onChange={(event) => setRenameValue(event.target.value)}
            />
            <DialogFooter>
              <DialogClose render={<Button type="button" variant="ghost" size="sm" />} disabled={renameBusy}>
                {m.common_cancel()}
              </DialogClose>
              <Button type="submit" variant="primary" size="sm" loading={renameBusy} disabled={!renameValid}>
                {m.common_save()}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
    </div>
  )
}
