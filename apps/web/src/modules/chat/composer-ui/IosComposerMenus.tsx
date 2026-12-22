import { useMemo, useState } from 'react'
import { useServerCapabilitiesQuery } from '@/data'
import { useMessages } from '@/infra/i18n'
import { useWorkdirBranches } from '@/modules/bots/settings/container/WorkdirsSection'
import { formatReasoningEffortLabel } from '@/shared/model-select/reasoning-effort'
import { ContextLifecycleDialog } from '../context-inspector'
import { formatCompactTokens, resolveCategoryLabel } from '../context-inspector/context-usage'
import { useComposerUsage } from './ComposerContextRow'
import { useWorkspaceChoices, type ComposerWorkspaceState } from './ComposerWorkspace'
import { useConnectorChoices } from './ConnectorMenu'
import { useAgentChoices, type AgentOptions } from './ExternalAgentControlBar'
import { buildPinnedGroups, MOBILE_SEARCH_THRESHOLD } from './ModelSelector'
import { getModelEffortChoices, type ChatModelSelection } from './useChatModelSelection'

export interface MenuProps {
  workspace: ComposerWorkspaceState
  workspaceDisabled: boolean
  modelSelection: ChatModelSelection
  agentOptions: AgentOptions
  contextModelId: string
  sessionId: string | null
  onOpenAppsSettings?: () => void
}

interface Row {
  id: string
  label: string
  detail?: string
  disabled?: boolean
  checked?: boolean
  warning?: boolean
  run?: () => void
}

interface Section {
  id: string
  title: string
  rows: Row[]
}

function useModelMenu({ models, activeModel, activeEffort, isLoading }: ChatModelSelection) {
  const m = useMessages()
  return useMemo(() => {
    const selectedModelId = activeModel?.id ?? ''
    const groups = buildPinnedGroups(models, models, selectedModelId)
    return {
      labels: {
        title: m.chat_modelOverride(), reasoningSection: m.v15_chat_thinkingEffort(),
        searchPlaceholder: m.bots_settings_searchModel(), noModels: m.chat_noModels(), loading: m.common_loading(),
      },
      selectedModelId, currentReasoningEffort: activeEffort, loading: isLoading,
      searchable: models.length > MOBILE_SEARCH_THRESHOLD, showGroupLabels: groups.length > 1,
      groups: groups.map(group => ({
        key: group.key, label: group.label,
        items: group.models.map(model => ({
          value: model.id, label: model.displayName, modelId: model.modelSlug,
          description: model.description, keywords: [model.providerName],
        })),
      })),
      reasoningEfforts: getModelEffortChoices(activeModel).map(value => ({
        value, label: formatReasoningEffortLabel(value, m),
      })),
    }
  }, [m, models, activeModel, activeEffort, isLoading])
}

function useAgentSections(options: AgentOptions) {
  const m = useMessages()
  const { controls, disabled, onToggleGoal, goalDraft, remoteFolder } = options
  const choices = useAgentChoices(options)
  const sections: Section[] = []
  if (controls.canSwitchAgent) {
    const rows: Row[] = [{
      id: 'memoh', label: m.chat_agentMemoh(), checked: !controls.isExternalAgent,
      disabled, run: () => controls.selectDraftAgent(null),
    }]
    for (const agent of choices.agents) {
      rows.push({ ...agent, id: 'agent:' + agent.id, detail: remoteFolder ? m.chat_agentNativeFolderOnly() : undefined })
    }
    if (controls.onOpenAgentsSettings) {
      rows.push({ id: 'addAgent', label: m.bots_agent_add(), disabled, run: controls.onOpenAgentsSettings })
    }
    sections.push({ id: 'agents', title: m.chat_agent(), rows })
  } else if (controls.isExternalAgent) {
    sections.push({ id: 'agents', title: m.chat_agent(), rows: [
      { id: 'active', label: controls.activeAgentName, disabled: true, checked: true },
    ] })
  }
  if (choices.showModes || choices.showGoal) {
    const rows: Row[] = []
    if (choices.showModes) {
      if (controls.applyOnNextTurn) rows.push({ id: 'next', label: m.chat_runtimeModeNextTurn(), disabled: true })
      for (const mode of choices.modeChoices) rows.push({ ...mode, id: 'mode:' + mode.id })
      if (controls.planModeSupported) {
        rows.push({
          id: 'plan', label: controls.planModeEnabled ? m.chat_planMode_disable() : m.chat_planMode_enable(),
          checked: controls.planModeEnabled, disabled: disabled || controls.modeChanging, run: controls.togglePlanMode,
        })
      }
    }
    if (choices.showGoal) {
      rows.push({ id: 'goal', label: choices.goalLabel, disabled: choices.goalLocked, checked: goalDraft, run: onToggleGoal })
    }
    sections.push({ id: 'modes', title: choices.modeLabel, rows })
  }
  return sections
}

function useWorkspaceSections({ workspace, workspaceDisabled, agentOptions }: MenuProps) {
  const m = useMessages()
  const { botId, teamId, canRead, canManage, folderId, folder, canExecute, targetsQuery, foldersQuery } = workspace
  const external = agentOptions.controls.isExternalAgent
  const choices = useWorkspaceChoices(workspace, external, workspaceDisabled)
  const git = useWorkdirBranches({
    botId, teamId, workdirId: canRead && folder && !folder.archived && folder.target_kind !== 'remote' && canExecute
      ? folderId ?? '' : '',
  })
  const sections: Section[] = []
  if (canRead && !external) {
    const disabled = choices.locked || Boolean(folderId)
    const rows: Row[] = choices.computers.map(item => ({
      ...item, id: 'computer:' + item.id, disabled: disabled || item.disabled,
    }))
    if (targetsQuery.isError) {
      rows.push({ id: 'retryTargets', label: m.common_retry(), run: () => void targetsQuery.refetch() })
    }
    if (canManage) {
      rows.push(
        { id: 'connect', label: m.chat_continueOn_addComputer(), disabled: disabled || choices.addPending, run: choices.addComputer },
        { id: 'access', label: m.chat_continueOn_manageAccess(), disabled, run: choices.showAccess },
      )
    }
    sections.push({ id: 'computers', title: m.chat_continueOn_label(), rows })
  }
  if (canRead && choices.canChooseFolder) {
    const disabled = choices.locked
    const rows: Row[] = []
    if (foldersQuery.isError) {
      rows.push({ id: 'retryFolders', label: m.common_retry(), run: () => void foldersQuery.refetch() })
    }
    if (folderId) rows.push({ id: 'detach', label: m.chat_folderDetachDraft(), disabled, run: () => workspace.selectFolder() })
    for (const item of choices.locations) {
      rows.push({ ...item, id: 'folder:' + item.id, disabled: disabled || item.disabled })
    }
    if (canManage) rows.push({ id: 'create', label: m.bots_folders_create(), disabled, run: choices.createFolder })
    sections.push({ id: 'folders', title: m.chat_folders(), rows })
  } else if (canRead && folderId) {
    sections.push({ id: 'folders', title: m.chat_folder(), rows: [
      { id: 'bound', label: choices.folderLabel, disabled: true, checked: true },
    ] })
  }
  if (git) {
    sections.push({
      id: 'git', title: m.chat_runtimeProject_chooseBranch(),
      rows: git.branches.map(name => ({
        id: 'branch:' + name, label: name, checked: name === git.branchState.branch,
        disabled: choices.locked || git.isBusy, run: () => void git.handleSwitchBranch(name),
      })),
    })
  }
  function refresh() {
    if (!canRead) return
    void targetsQuery.refetch()
    if (choices.canChooseFolder) void foldersQuery.refetch()
    if (git) void git.branchQuery.refetch()
  }
  return { sections, dialogs: choices.dialogs, refresh }
}

function useAppSections({ workspace: { botId, teamId }, onOpenAppsSettings }: MenuProps) {
  const m = useMessages()
  const [browse, setBrowse] = useState(false)
  const capabilities = useServerCapabilitiesQuery({ teamId, enabled: Boolean(onOpenAppsSettings) })
  const available = Boolean(onOpenAppsSettings && botId && !capabilities.isPlaceholderData && capabilities.data?.connectors)
  const choices = useConnectorChoices({
    botId, teamId, mobile: true, onClose: () => setBrowse(false), onManage: () => onOpenAppsSettings?.(),
  }, '', available && browse)
  const sections: Section[] = []
  if (available) {
    const rows: Row[] = []
    if (choices.failed.length) {
      rows.push({
        id: 'retryApps', label: m.connectors_loadFailed(), detail: m.common_retry(),
        run: () => choices.failed.forEach(query => void query.refetch()),
      })
    } else if (choices.loading) {
      rows.push({ id: 'loading', label: m.common_loading(), disabled: true })
    } else {
      for (const row of choices.rows) {
        rows.push({ id: 'app:' + row.key, label: row.label, detail: row.hint, disabled: row.disabled, run: row.onClick })
      }
    }
    sections.push({ id: 'apps', title: '', rows }, {
      id: 'manage', title: '', rows: [{ id: 'manage', label: m.chat_manageConnectors(), run: choices.manage }],
    })
  }
  return { available, sections, open: () => setBrowse(true) }
}

export function useIosComposerMenus(props: MenuProps) {
  const m = useMessages()
  const { workspace: { botId, teamId }, sessionId, contextModelId } = props
  const [inspect, setInspect] = useState(false)
  const models = useModelMenu(props.modelSelection)
  const workspace = useWorkspaceSections(props)
  const agents = useAgentSections(props.agentOptions)
  const apps = useAppSections(props)
  const usage = useComposerUsage({ botId, teamId, sessionId: sessionId ?? '', modelId: contextModelId })
  const tools = [...agents, ...workspace.sections]
  if (usage && sessionId) {
    tools.push({
      id: 'usage', title: usage.usageTitle, rows: [
        { id: 'usage', label: usage.tokenCount, disabled: true },
        ...usage.metrics.segments.map(segment => ({
          id: 'usage:' + segment.key, label: resolveCategoryLabel(segment.key, m),
          detail: formatCompactTokens(segment.tokens), disabled: true,
        })),
        { id: 'inspect', label: m.chat_lifecycle_title(), run: () => setInspect(true) },
      ],
    })
  }
  const add = [
    { id: 'photos', title: m.chat_pickPhotos(), icon: 'photo.on.rectangle' },
    { id: 'camera', title: m.chat_takePhoto(), icon: 'camera' },
    { id: 'files', title: m.chat_attachFiles(), icon: 'folder' },
  ]
  if (apps.available) add.push({ id: 'apps', title: m.chat_apps(), icon: 'square.grid.2x2' })

  // Only presentation data crosses the bridge. Resolve actions against the
  // current choices after dismissal, including any intervening permission change.
  const menus = JSON.stringify({
    done: m.computerAccess_done(), search: m.common_search(), appsTitle: m.chat_apps(),
    empty: m.supermarket_noResults(), remove: m.chat_queue_remove(),
    add: add.map(item => ({ ...item, checked: false, disabled: false, children: [] })),
    models, tools, apps: apps.sections,
  })
  function choose(id: string) {
    for (const section of [...tools, ...apps.sections]) {
      const row = section.rows.find(item => item.id === id)
      if (row && !row.disabled) return row.run?.()
    }
  }
  function openPanel(id: string) {
    if (id === 'apps') apps.open()
    if (id === 'tools') workspace.refresh()
  }
  const dialogs = (
    <>
      {workspace.dialogs}
      {inspect && sessionId && (
        <ContextLifecycleDialog open onOpenChange={setInspect} botId={botId} sessionId={sessionId} teamId={teamId} />
      )}
    </>
  )
  return { menus, choose, openPanel, dialogs, hasTools: tools.length > 0 }
}
