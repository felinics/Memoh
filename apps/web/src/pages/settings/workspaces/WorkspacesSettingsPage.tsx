import {
  isInvalidPageTokenError,
  parseApiError,
  WorkspaceLifecycle,
  WorkspaceOwnerScope,
  type Workspace,
} from '@memoh/api-sdk'
import { ComputerIcon } from '@memohai/icon/ui'
import {
  ActionMenu,
  Badge,
  Button,
  CalloutBanner,
  ConfirmDialog,
  EmptyState,
  IconButton,
  MobileTopBarButton,
  ModalShellTitleAction,
  SettingsSection,
  Spinner,
  StatusDot,
  TargetScope,
  useUiTarget,
} from '@memohai/ui'
import { useQueryClient } from '@tanstack/react-query'
import { MoreHorizontal, Pause, Play, Plus, RefreshCw, ShieldAlert, Trash2 } from 'lucide-react'
import { useCallback, useLayoutEffect, useState } from 'react'
import { toast } from 'sonner'
import {
  canManageWorkspace,
  timestampToDate,
  useDeleteWorkspaceMutation,
  useDisableWorkspaceMutation,
  useEnableWorkspaceMutation,
  useWorkspaceSessionKey,
  useWorkspacesListQuery,
  useWorkspaceTenantAccessQuery,
  workspaceConnectionState,
  workspaceKeys,
  type WorkspaceIdentity,
} from '@/data'
import { useLocale, useMessages, type Messages } from '@/infra/i18n'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { formatDateTime } from '@/shared/format/datetime'
import { useSettingsPages } from '@/shared/routing'
import { ConnectWorkspaceDialog } from './ConnectWorkspaceDialog'
import { clearPortalHandle, useWorkspaceEnrollment } from './useWorkspaceEnrollment'

type PendingAction =
  | { readonly kind: 'disable'; readonly workspace: Workspace }
  | { readonly kind: 'delete'; readonly workspace: Workspace }

function resolveStatusPresentation(workspace: Workspace, m: Messages) {
  if (workspace.lifecycle === WorkspaceLifecycle.DISABLED) {
    return {
      dotStatus: 'neutral' as const,
      pulse: false,
      badgeVariant: 'neutral' as const,
      label: m.workspaces_statusDisabled(),
    }
  }
  const state = workspaceConnectionState(workspace)
  if (state === 'online') {
    return {
      dotStatus: 'ok' as const,
      pulse: true,
      badgeVariant: 'ok' as const,
      label: m.workspaces_statusOnline(),
    }
  }
  if (state === 'offline') {
    return {
      dotStatus: 'neutral' as const,
      pulse: false,
      badgeVariant: 'neutral' as const,
      label: m.workspaces_statusOffline(),
    }
  }
  return {
    dotStatus: 'warning' as const,
    pulse: false,
    badgeVariant: 'warning' as const,
    label: m.workspaces_statusUnknown(),
  }
}

function formatPlatform(workspace: Workspace): string {
  const os = workspace.environment?.os?.trim() ?? ''
  const arch = workspace.environment?.arch?.trim() ?? ''
  if (os && arch) return `${os} / ${arch}`
  return os || arch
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
  const { locale } = useLocale()
  const isMobile = useSettingsPages()
  const queryClient = useQueryClient()

  const [pageToken, setPageToken] = useState('')
  const [connectOpen, setConnectOpen] = useState(false)
  const [pendingAction, setPendingAction] = useState<PendingAction | null>(null)

  const listQuery = useWorkspacesListQuery(identity, pageToken)
  const disableMutation = useDisableWorkspaceMutation(identity)
  const enableMutation = useEnableWorkspaceMutation(identity)
  const deleteMutation = useDeleteWorkspaceMutation(identity)

  const invalidateList = useCallback(() => {
    void queryClient.invalidateQueries({
      queryKey: workspaceKeys.listAll(identity.tenantId, identity.userId),
    })
  }, [identity.tenantId, identity.userId, queryClient])

  const handleAccessLost = useCallback(() => {
    setConnectOpen(false)
    setPendingAction(null)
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

  const handleEnable = async (workspace: Workspace) => {
    try {
      await enableMutation.mutateAsync(workspace.id)
      toast.success(m.workspaces_enableDone())
    } catch (error) {
      toastApiError(error, m.common_requestFailed(), { m })
    }
  }

  const handleConfirmPendingAction = async () => {
    if (!pendingAction) return
    const target = pendingAction
    try {
      if (target.kind === 'disable') {
        await disableMutation.mutateAsync(target.workspace.id)
        toast.success(m.workspaces_disableDone())
      } else {
        await deleteMutation.mutateAsync(target.workspace.id)
        toast.success(m.workspaces_deleteDone())
      }
      setPendingAction(null)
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
    <div className="flex flex-col gap-5">
      {isMobile ? (
        <ModalShellTitleAction>
          <MobileTopBarButton
            label={m.workspaces_connectButton()}
            onClick={openConnect}
          >
            <Plus size={20} strokeWidth={1.85} aria-hidden="true" />
          </MobileTopBarButton>
        </ModalShellTitleAction>
      ) : (
        <ModalShellTitleAction>
          <div className="flex items-center gap-2">
            <IconButton
              label={m.common_refresh()}
              size="sm"
              quiet
              disabled={listQuery.isFetching}
              onClick={() => void listQuery.refetch()}
            >
              <RefreshCw
                size={15}
                strokeWidth={1.75}
                className={listQuery.isFetching ? 'animate-spin' : undefined}
                aria-hidden="true"
              />
            </IconButton>
            <Button
              variant="primary"
              size="sm"
              leadingIcon={<Plus size={14} strokeWidth={1.75} aria-hidden="true" />}
              onClick={openConnect}
            >
              {m.workspaces_connectButton()}
            </Button>
          </div>
        </ModalShellTitleAction>
      )}

      {listQuery.isError && hasData && !invalidPageToken && (
        <CalloutBanner
          tone="warning"
          description={formatLocalizedApiError(listQuery.error, m.common_loadFailed(), { m }).message}
          action={
            <Button
              size="xs"
              variant="secondary"
              loading={listQuery.isFetching}
              onClick={() => void listQuery.refetch()}
            >
              {m.common_retry()}
            </Button>
          }
        />
      )}

      {listQuery.isPending ? (
        <div className="flex min-h-[200px] items-center justify-center">
          <Spinner size="md" />
        </div>
      ) : listQuery.isError && (!hasData || invalidPageToken) ? (
        <CalloutBanner
          tone="danger"
          description={formatLocalizedApiError(listQuery.error, m.common_loadFailed(), { m }).message}
          action={
            <Button
              size="xs"
              variant="secondary"
              loading={listQuery.isFetching}
              onClick={() => {
                if (invalidPageToken && pageToken) {
                  setPageToken('')
                } else {
                  void listQuery.refetch()
                }
              }}
            >
              {m.common_retry()}
            </Button>
          }
        />
      ) : items.length === 0 ? (
        <SettingsSection description={m.workspaces_description()}>
          <EmptyState
            icon={<ComputerIcon size={28} strokeWidth={1.5} aria-hidden="true" />}
            title={m.workspaces_emptyTitle()}
            description={m.workspaces_emptyDescription()}
            action={
              <Button
                variant="primary"
                size="sm"
                leadingIcon={<Plus size={14} strokeWidth={1.75} aria-hidden="true" />}
                onClick={openConnect}
              >
                {m.workspaces_connectButton()}
              </Button>
            }
          />
        </SettingsSection>
      ) : (
        <SettingsSection
          description={m.workspaces_description()}
          dividerInset="1rem"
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
          {items.map((workspace) => {
            const status = resolveStatusPresentation(workspace, m)
            const platformLabel = formatPlatform(workspace)
            const createdDate = timestampToDate(workspace.createdAt)
            const createdLabel = createdDate
              ? m.workspaces_registeredAt({ time: formatDateTime(createdDate, { locale }) })
              : ''
            const metaParts = [platformLabel, createdLabel].filter(Boolean)
            const manageable = canManageWorkspace(workspace, identity.userId, canManageTenant)
            const isDisabled = workspace.lifecycle === WorkspaceLifecycle.DISABLED
            const isTenantScoped = workspace.ownerScope === WorkspaceOwnerScope.TENANT

            return (
              <div
                key={workspace.id}
                className="flex items-center justify-between gap-3 px-4 py-3.5"
              >
                <div className="flex min-w-0 flex-1 items-start gap-3">
                  <StatusDot
                    status={status.dotStatus}
                    pulse={status.pulse}
                    label={status.label}
                    className="mt-1.5"
                  />
                  <div className="min-w-0 flex-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="truncate text-[14px] font-medium text-ink">
                        <bdi>{workspace.name}</bdi>
                      </span>
                      <Badge variant={status.badgeVariant} size="xs">
                        {status.label}
                      </Badge>
                      <Badge variant="surface" size="xs">
                        {isTenantScoped ? m.workspaces_scopeTenant() : m.workspaces_scopeUser()}
                      </Badge>
                    </div>
                    {metaParts.length > 0 && (
                      <p className="mt-1 truncate text-[12px] text-ink-3">
                        {metaParts.join(' · ')}
                      </p>
                    )}
                  </div>
                </div>

                {manageable && (
                  <ActionMenu
                    disabled={actionBusy}
                    trigger={
                      <IconButton
                        label={m.workspaces_actionsLabel()}
                        size="xs"
                        quiet
                        disabled={actionBusy}
                      >
                        <MoreHorizontal size={16} strokeWidth={1.75} aria-hidden="true" />
                      </IconButton>
                    }
                    items={[
                      isDisabled
                        ? {
                            id: 'enable',
                            label: m.workspaces_enableAction(),
                            icon: <Play size={14} strokeWidth={1.75} aria-hidden="true" />,
                            onSelect: () => {
                              void handleEnable(workspace)
                            },
                          }
                        : {
                            id: 'disable',
                            label: m.workspaces_disableAction(),
                            icon: <Pause size={14} strokeWidth={1.75} aria-hidden="true" />,
                            onSelect: () => {
                              setPendingAction({ kind: 'disable', workspace })
                            },
                          },
                      {
                        id: 'delete',
                        label: m.workspaces_deleteAction(),
                        destructive: true,
                        separate: true,
                        icon: <Trash2 size={14} strokeWidth={1.75} aria-hidden="true" />,
                        onSelect: () => {
                          setPendingAction({ kind: 'delete', workspace })
                        },
                      },
                    ]}
                  />
                )}
              </div>
            )
          })}
        </SettingsSection>
      )}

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

      <ConfirmDialog
        open={pendingAction !== null}
        onOpenChange={(open) => {
          if (!open && !actionBusy) setPendingAction(null)
        }}
        title={
          pendingAction?.kind === 'disable'
            ? m.workspaces_disableTitle()
            : m.workspaces_deleteTitle()
        }
        description={
          pendingAction?.kind === 'disable'
            ? m.workspaces_disableDescription()
            : m.workspaces_deleteDescription()
        }
        detail={pendingAction?.workspace.name}
        confirmLabel={
          pendingAction?.kind === 'disable'
            ? m.workspaces_disableConfirm()
            : m.workspaces_deleteConfirm()
        }
        cancelLabel={m.common_cancel()}
        variant={pendingAction?.kind === 'disable' ? 'primary' : 'danger'}
        loading={disableMutation.isPending || deleteMutation.isPending}
        cancelDisabled={actionBusy}
        onConfirm={() => {
          void handleConfirmPendingAction()
        }}
      />
    </div>
  )
}
