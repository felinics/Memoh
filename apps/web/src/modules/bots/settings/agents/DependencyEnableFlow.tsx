import { useEffect, useRef, useState } from 'react'
import { toast } from 'sonner'
import {
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@memohai/ui'
import {
  appDisplayName,
  currentWorkspaceSessionKey,
  dependencyDisplayName,
  fetchSupermarketAppDetail,
  hasApiErrorCorrelation,
  preflightDependencies,
  useAppOperationsStore,
  useCurrentTeamId,
  useStartContainerMutation,
  type AppOperation,
  type DependencyItem,
} from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared'
import { AppProgressDialog, notifyAppBackgroundOutcome } from '@/shared/app-operations'
import {
  buildApiErrorToastOptions,
  formatLocalizedApiError,
  toastApiError,
} from '@/shared/feedback/toast-error'
import type { BotSettingsSectionId } from '../types'
import { DependencyKvList, type DependencyKvRow } from '../apps/DependencyKvList'
import {
  agentDependencyRequirement,
  dependencyItemFromPreflight,
  resolveEnableFlowStep,
  type BotAgentItem,
  type EnableFlowRequirement,
} from './agent-helpers'

const DEPENDENCY_REGISTRY = 'memoh'

export interface DependencyEnableFlowController {
  readonly checking: boolean
  readonly name: string
  readonly item: DependencyItem | null
  readonly workspaceOpen: boolean
  readonly workspaceState: 'not_running' | 'missing'
  readonly starting: boolean
  readonly confirmOpen: boolean
  readonly installing: boolean
  readonly progressOpen: boolean
  readonly operationKey: string | null
  readonly run: (agent: BotAgentItem) => Promise<boolean>
  readonly cancel: () => void
  readonly handleWorkspaceOpenChange: (open: boolean) => void
  readonly handleStartAndContinue: () => Promise<void>
  readonly handleConfirmOpenChange: (open: boolean) => void
  readonly handleConfirmedInstall: () => Promise<void>
  readonly handleProgressOpenChange: (open: boolean) => void
}

export function useDependencyEnableFlow({
  botId,
  teamId,
  scope,
}: {
  readonly botId: string
  readonly teamId?: string
  readonly scope: string
}): DependencyEnableFlowController {
  const m = useMessages()
  const { locale } = useLocale()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? activeTeamId
  const startContainer = useStartContainerMutation()

  const mountedRef = useRef(true)
  const generationRef = useRef(0)
  const settleRef = useRef<((ok: boolean) => void) | null>(null)
  const requirementRef = useRef<(EnableFlowRequirement & { scope: string }) | null>(null)

  const [checking, setChecking] = useState(false)
  const [item, setItem] = useState<DependencyItem | null>(null)
  const [workspaceOpen, setWorkspaceOpen] = useState(false)
  const [workspaceState, setWorkspaceState] = useState<'not_running' | 'missing'>('not_running')
  const [starting, setStarting] = useState(false)
  const [confirmOpen, setConfirmOpen] = useState(false)
  const [installing, setInstalling] = useState(false)
  const [progressOpen, setProgressOpen] = useState(false)
  const [operationKey, setOperationKey] = useState<string | null>(null)
  const retainedOperationKey = useRetainedValue(operationKey, progressOpen)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      generationRef.current += 1
      const resolve = settleRef.current
      settleRef.current = null
      requirementRef.current = null
      resolve?.(false)
    }
  }, [])

  function finish(ok: boolean) {
    generationRef.current += 1
    setChecking(false)
    const resolve = settleRef.current
    settleRef.current = null
    requirementRef.current = null
    setWorkspaceOpen(false)
    setConfirmOpen(false)
    setProgressOpen(false)
    setOperationKey(null)
    resolve?.(ok)
  }

  function toastPreflightMessage(message: string, source: unknown) {
    if (hasApiErrorCorrelation(source)) {
      const view = formatLocalizedApiError(source, message)
      toast.error(message, buildApiErrorToastOptions(view))
    } else {
      toast.error(message)
    }
  }

  async function preflight(declared: EnableFlowRequirement, afterInstall = false) {
    const currentGeneration = generationRef.current
    setChecking(true)
    let step
    let preflightResponse: unknown
    try {
      const response = await preflightDependencies(botId, [declared.dependencyId], { teamId })
      preflightResponse = response
      if (!mountedRef.current || !settleRef.current || currentGeneration !== generationRef.current) {
        return
      }
      step = resolveEnableFlowStep(declared, response)
    } catch (error) {
      if (currentGeneration !== generationRef.current) return
      toastApiError(error, m.bots_dependencies_preflight_failed(), { prefixFallback: true })
      finish(false)
      return
    } finally {
      if (mountedRef.current && currentGeneration === generationRef.current) {
        setChecking(false)
      }
    }

    if (afterInstall && (step.kind === 'install' || step.kind === 'workspace')) {
      toastPreflightMessage(m.bots_dependencies_preflight_notReady(), preflightResponse)
      finish(false)
      return
    }
    switch (step.kind) {
      case 'satisfied':
        finish(true)
        return
      case 'workspace':
        setWorkspaceState(step.state)
        setWorkspaceOpen(true)
        return
      case 'platform_unsupported': {
        setItem(step.item)
        const depName = dependencyDisplayName(step.item, locale)
        toastPreflightMessage(
          m.bots_dependencies_preflight_platformUnsupported({ name: depName }),
          preflightResponse,
        )
        finish(false)
        return
      }
      case 'install': {
        setItem(step.item)
        const running = useAppOperationsStore
          .getState()
          .get(botId, DEPENDENCY_REGISTRY, step.item.id)
        if (running?.status === 'running') {
          setOperationKey(running.key)
          setProgressOpen(true)
          return
        }
        setConfirmOpen(true)
        return
      }
      default:
        toastPreflightMessage(m.bots_dependencies_preflight_failed(), preflightResponse)
        finish(false)
    }
  }

  async function run(agent: BotAgentItem): Promise<boolean> {
    const declared = agentDependencyRequirement(agent)
    if (!declared) return true
    if (!mountedRef.current || settleRef.current) return false
    return new Promise<boolean>((resolve) => {
      settleRef.current = resolve
      requirementRef.current = { ...declared, scope }
      setItem(dependencyItemFromPreflight(declared))
      void preflight(declared)
    })
  }

  function handleWorkspaceOpenChange(nextOpen: boolean) {
    if (nextOpen || starting) return
    finish(false)
  }

  async function handleStartAndContinue() {
    if (starting) return
    const declared = requirementRef.current
    if (!declared) {
      finish(false)
      return
    }
    setStarting(true)
    try {
      await startContainer.mutateAsync({ botId, teamId, scope: declared.scope })
    } catch (error) {
      toastApiError(error, m.bots_container_startFailed())
      return
    } finally {
      if (mountedRef.current) setStarting(false)
    }
    if (!mountedRef.current || !settleRef.current) return
    setWorkspaceOpen(false)
    await preflight(declared)
  }

  function handleConfirmOpenChange(nextOpen: boolean) {
    if (!nextOpen && !installing) {
      finish(false)
    }
  }

  function handleBackgroundDone(operation: AppOperation) {
    const hint = m.bots_agent_dependencyInstalledEnableHint({ name: operation.name })
    notifyAppBackgroundOutcome(operation, m, hint)
  }

  async function handleConfirmedInstall() {
    const depId = item?.id?.trim() ?? ''
    if (!depId || installing) {
      if (!depId) finish(false)
      return
    }
    const currentGeneration = generationRef.current
    setInstalling(true)
    try {
      const data = await fetchSupermarketAppDetail(DEPENDENCY_REGISTRY, depId, { teamId })
      if (!mountedRef.current || currentGeneration !== generationRef.current) return
      if (!scope || scope !== requirementRef.current?.scope || scope !== currentWorkspaceSessionKey()) {
        toast.error(m.bots_dependencies_preflight_failed())
        finish(false)
        return
      }
      if (!data.revision) {
        throw new Error('missing revision')
      }
      const result = useAppOperationsStore.getState().start({
        botId,
        teamId: resolvedTeamId,
        registryId: DEPENDENCY_REGISTRY,
        appId: depId,
        name: appDisplayName(data, locale),
        action: 'install',
        connectorPlan: { connectors: data.connectors },
        install: {
          registryId: DEPENDENCY_REGISTRY,
          appId: depId,
          revision: data.revision,
        },
        onBackgroundDone: handleBackgroundDone,
      })
      setConfirmOpen(false)
      switch (result.kind) {
        case 'started':
        case 'running':
          setOperationKey(result.operation.key)
          setProgressOpen(true)
          return
        case 'busy':
          toast.error(m.apps_busy())
          finish(false)
          return
        default:
          finish(false)
      }
    } catch (error) {
      if (currentGeneration !== generationRef.current) return
      toastApiError(error, m.supermarket_loadError())
      finish(false)
    } finally {
      if (mountedRef.current) setInstalling(false)
    }
  }

  function handleProgressOpenChange(nextOpen: boolean) {
    if (nextOpen) return
    const currentOp = operationKey
      ? useAppOperationsStore.getState().operations[operationKey]
      : undefined
    const declared = requirementRef.current
    if (!declared || currentOp?.status !== 'done' || currentOp.result !== 'installed'
      || currentOp.botId !== botId || currentOp.teamId !== resolvedTeamId
      || currentOp.actorScope !== declared.scope || currentOp.appId !== declared.dependencyId
      || currentOp.registryId !== DEPENDENCY_REGISTRY) {
      finish(false)
      return
    }
    // The marketplace reports installation, while only the workspace can
    // confirm that the command is available to this Agent.
    setProgressOpen(false)
    setOperationKey(null)
    void preflight(declared, true)
  }

  const name = item ? dependencyDisplayName(item, locale) : ''

  return {
    checking,
    name,
    item,
    workspaceOpen,
    workspaceState,
    starting,
    confirmOpen,
    installing,
    progressOpen,
    operationKey: progressOpen ? operationKey : retainedOperationKey,
    run,
    cancel: () => finish(false),
    handleWorkspaceOpenChange,
    handleStartAndContinue,
    handleConfirmOpenChange,
    handleConfirmedInstall,
    handleProgressOpenChange,
  }
}

export interface DependencyEnableFlowDialogsProps {
  readonly flow: DependencyEnableFlowController
  readonly onNavigateSettings?: (section: BotSettingsSectionId) => void
}

export function DependencyEnableFlowDialogs({
  flow,
  onNavigateSettings,
}: DependencyEnableFlowDialogsProps) {
  const m = useMessages()
  const workspaceRows: readonly DependencyKvRow[] = [
    {
      label: m.bots_dependencies_confirm_dependency(),
      value: flow.item?.id,
      mono: true,
    },
  ]

  function handleGoToContainer() {
    flow.cancel()
    onNavigateSettings?.('container')
  }

  return (
    <>
      <Dialog open={flow.workspaceOpen} onOpenChange={flow.handleWorkspaceOpenChange}>
        <DialogContent size="lg">
          <DialogHeader className="min-w-0">
            <DialogTitle className="break-words">
              {flow.workspaceState === 'missing'
                ? m.bots_dependencies_preflight_workspaceMissingTitle()
                : m.bots_dependencies_preflight_workspaceNotRunningTitle()}
            </DialogTitle>
            <DialogDescription className="break-words">
              {m.bots_dependencies_preflight_workspaceNotRunningDescription({ name: flow.name })}
            </DialogDescription>
          </DialogHeader>

          <DialogBody className="min-w-0">
            <DependencyKvList rows={workspaceRows} className="text-[13.5px]" />
          </DialogBody>

          <DialogFooter className="min-w-0 items-center gap-2">
            <Button
              type="button"
              variant="secondary"
              size="sm"
              disabled={flow.starting}
              onClick={flow.cancel}
            >
              {m.common_cancel()}
            </Button>
            {onNavigateSettings && (
              <Button
                type="button"
                variant="secondary"
                size="sm"
                disabled={flow.starting}
                onClick={handleGoToContainer}
              >
                {m.bots_dependencies_workspace_goToContainer()}
              </Button>
            )}
            {flow.workspaceState === 'not_running' && (
              <Button
                type="button"
                variant="primary"
                size="sm"
                loading={flow.starting}
                onClick={() => {
                  void flow.handleStartAndContinue()
                }}
              >
                {m.bots_dependencies_preflight_startAndContinue()}
              </Button>
            )}
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={flow.confirmOpen} onOpenChange={flow.handleConfirmOpenChange}>
        <DialogContent size="lg">
          <DialogHeader className="min-w-0">
            <DialogTitle className="break-words">
              {m.bots_dependencies_confirm_installTitle({ name: flow.name })}
            </DialogTitle>
            <DialogDescription className="break-words">
              {m.apps_enableFlow_installDescription({ name: flow.name })}
            </DialogDescription>
          </DialogHeader>

          <DialogBody className="min-w-0">
            <DependencyKvList rows={workspaceRows} className="text-[13.5px]" />
          </DialogBody>

          <DialogFooter className="min-w-0 items-center gap-2">
            <Button
              type="button"
              variant="secondary"
              size="sm"
              disabled={flow.installing}
              onClick={flow.cancel}
            >
              {m.common_cancel()}
            </Button>
            <Button
              type="button"
              variant="primary"
              size="sm"
              loading={flow.installing}
              onClick={() => {
                void flow.handleConfirmedInstall()
              }}
            >
              {m.bots_dependencies_confirm_installAndEnable()}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <AppProgressDialog
        open={flow.progressOpen}
        onOpenChange={flow.handleProgressOpenChange}
        operationKey={flow.operationKey}
        name={flow.name}
        action="install"
      />
    </>
  )
}
