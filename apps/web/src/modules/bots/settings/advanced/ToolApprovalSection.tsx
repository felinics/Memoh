import { Fragment, useEffect, useRef, useState } from 'react'
import {
  Button,
  FieldStack,
  InlineLoadingRow,
  SegmentedControl,
  SegmentedItem,
  SettingsRow,
  SettingsSection,
  Switch,
  Textarea,
  useTargetPendingBarrier,
  useUiTarget,
} from '@memohai/ui'
import {
  useUpdateWorkspaceTargetToolApprovalMutation,
  useWorkspaceTargetsQuery,
} from '@/data'
import { type Messages, useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { toastApiError } from '@/shared/feedback/toast-error'
import { targetDisplayName } from '../../shared/workspace-targets'
import {
  cloneToolApprovalConfig,
  defaultToolApprovalConfig,
  formatToolApprovalRules,
  normalizeToolApprovalConfig,
  parseToolApprovalRules,
  toolApprovalConfigsEqual,
  type ApprovalTool,
  type ToolApprovalConfig,
  type ToolApprovalMode,
  type WorkspaceTargetKind,
} from './tool-approval-config'

type RuleKind = 'bypass' | 'force'

const APPROVAL_TOOLS: readonly ApprovalTool[] = ['read', 'write', 'exec']
const APPROVAL_MODES: readonly ToolApprovalMode[] = ['allow', 'ask', 'deny']

interface ValidWorkspaceTarget {
  readonly target_id: string
  readonly kind: string
  readonly name?: string
  readonly tool_approval?: {
    readonly read?: string
    readonly write?: string
    readonly exec?: string
  }
  readonly tool_approval_config?: unknown
}

function targetKindOf(target: Pick<ValidWorkspaceTarget, 'kind'>): WorkspaceTargetKind {
  return target.kind === 'remote' ? 'remote' : 'native'
}

function toolNameLabel(tool: ApprovalTool, m: Messages): string {
  switch (tool) {
    case 'read':
      return m.bots_toolApproval_toolNames_read()
    case 'write':
      return m.bots_toolApproval_toolNames_write()
    case 'exec':
      return m.bots_toolApproval_toolNames_exec()
  }
}

function toolDescriptionLabel(tool: ApprovalTool, m: Messages): string {
  switch (tool) {
    case 'read':
      return m.bots_toolApproval_tools_read()
    case 'write':
      return m.bots_toolApproval_tools_write()
    case 'exec':
      return m.bots_toolApproval_tools_exec()
  }
}

function modeLabel(mode: ToolApprovalMode, m: Messages): string {
  switch (mode) {
    case 'allow':
      return m.bots_toolApproval_modes_allow()
    case 'ask':
      return m.bots_toolApproval_modes_ask()
    case 'deny':
      return m.bots_toolApproval_modes_deny()
  }
}

function rulePlaceholder(tool: ApprovalTool, kind: RuleKind, m: Messages): string {
  if (tool === 'exec') {
    return kind === 'bypass'
      ? m.bots_toolApproval_placeholders_execBypass()
      : m.bots_toolApproval_placeholders_execMustReview()
  }
  return kind === 'bypass'
    ? m.bots_toolApproval_placeholders_fileBypass()
    : m.bots_toolApproval_placeholders_fileMustReview()
}

function readCommittedRules(
  config: ToolApprovalConfig,
  tool: ApprovalTool,
  kind: RuleKind,
): readonly string[] {
  if (tool === 'exec') {
    return kind === 'bypass' ? config.exec.bypass_commands : config.exec.force_review_commands
  }
  return kind === 'bypass' ? config[tool].bypass_globs : config[tool].force_review_globs
}

export interface ToolApprovalSectionProps {
  readonly botId: string
  readonly teamId?: string
}

export function ToolApprovalSection({ botId, teamId }: ToolApprovalSectionProps) {
  const m = useMessages()
  const targetsQuery = useWorkspaceTargetsQuery(botId, { teamId })
  const updateToolApproval = useUpdateWorkspaceTargetToolApprovalMutation()

  const [dirtyConfigs, setDirtyConfigs] = useState<Readonly<Record<string, ToolApprovalConfig>>>(
    () => ({}),
  )
  const [ruleDrafts, setRuleDrafts] = useState<Readonly<Record<string, string>>>(() => ({}))

  const scopeKey = `${teamId ?? ''}:${botId}`
  const [prevScopeKey, setPrevScopeKey] = useState(scopeKey)
  if (scopeKey !== prevScopeKey) {
    setPrevScopeKey(scopeKey)
    setDirtyConfigs({})
    setRuleDrafts({})
  }

  // Per-bot, per-target serialized save queue prevents out-of-order PUT overwrites while
  // keeping user edits responsive and retaining typed rules on save errors.
  const pendingSavesRef = useRef<Map<string, ToolApprovalConfig>>(new Map())
  const inflightTargetsRef = useRef<Set<string>>(new Set())
  const mountedRef = useRef(true)
  const activeScopeRef = useRef(scopeKey)

  useEffect(() => {
    activeScopeRef.current = scopeKey
  }, [scopeKey])

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  const validTargets: ValidWorkspaceTarget[] = (targetsQuery.data?.targets ?? []).flatMap(
    (target) => {
      if (
        typeof target.target_id !== 'string'
        || target.target_id.length === 0
        || typeof target.kind !== 'string'
        || target.kind.length === 0
      ) {
        return []
      }
      return [
        {
          target_id: target.target_id,
          kind: target.kind,
          name: target.name,
          tool_approval: target.tool_approval,
          tool_approval_config: target.tool_approval_config,
        },
      ]
    },
  )

  const serverConfigs = new Map<string, ToolApprovalConfig>()
  for (const target of validTargets) {
    serverConfigs.set(
      target.target_id,
      normalizeToolApprovalConfig(
        target.tool_approval_config,
        target.tool_approval ?? {},
        targetKindOf(target),
      ),
    )
  }

  function configFor(target: ValidWorkspaceTarget): ToolApprovalConfig {
    return (
      dirtyConfigs[target.target_id]
      ?? serverConfigs.get(target.target_id)
      ?? defaultToolApprovalConfig(targetKindOf(target))
    )
  }

  function queueKeyFor(saveBotId: string, targetId: string): string {
    return `${saveBotId}:${targetId}`
  }

  async function drainTargetSave(
    saveBotId: string,
    saveTeamId: string | undefined,
    saveScopeKey: string,
    targetId: string,
  ) {
    const queueKey = queueKeyFor(saveBotId, targetId)
    if (inflightTargetsRef.current.has(queueKey)) return
    inflightTargetsRef.current.add(queueKey)
    let savedAny = false
    let lastFailed = false
    let lastSavedConfig: ToolApprovalConfig | null = null

    try {
      while (pendingSavesRef.current.has(queueKey)) {
        if (!mountedRef.current || activeScopeRef.current !== saveScopeKey) {
          pendingSavesRef.current.delete(queueKey)
          return
        }
        const nextConfig = pendingSavesRef.current.get(queueKey)!
        pendingSavesRef.current.delete(queueKey)
        try {
          await updateToolApproval.mutateAsync({
            botId: saveBotId,
            targetId,
            teamId: saveTeamId,
            body: {
              enabled: nextConfig.enabled,
              read: nextConfig.read.mode,
              write: nextConfig.write.mode,
              exec: nextConfig.exec.mode,
              tool_approval_config: nextConfig,
            },
          })
          savedAny = true
          lastFailed = false
          lastSavedConfig = nextConfig
        } catch (error) {
          lastFailed = true
          if (mountedRef.current && activeScopeRef.current === saveScopeKey) {
            toastApiError(error, m.bots_toolApproval_saveFailed())
          }
          // Continue draining if a newer edit for this target was queued while the failed save was in-flight.
        }
      }
      if (
        savedAny
        && !lastFailed
        && !pendingSavesRef.current.has(queueKey)
        && mountedRef.current
        && activeScopeRef.current === saveScopeKey
      ) {
        await targetsQuery.refetch()
        if (!mountedRef.current || activeScopeRef.current !== saveScopeKey) return
        const settledConfig = lastSavedConfig
        setDirtyConfigs((prev) => {
          if (settledConfig && prev[targetId] !== settledConfig) {
            return prev
          }
          const copy = { ...prev }
          delete copy[targetId]
          return copy
        })
      }
    } finally {
      inflightTargetsRef.current.delete(queueKey)
    }
  }

  function enqueueConfigSave(targetId: string, nextConfig: ToolApprovalConfig) {
    const queueKey = queueKeyFor(botId, targetId)
    setDirtyConfigs((prev) => ({ ...prev, [targetId]: nextConfig }))
    pendingSavesRef.current.set(queueKey, nextConfig)
    void drainTargetSave(botId, teamId, scopeKey, targetId)
  }

  function handleToggleEnabled(target: ValidWorkspaceTarget, enabled: boolean) {
    const next = cloneToolApprovalConfig(configFor(target))
    next.enabled = enabled
    enqueueConfigSave(target.target_id, next)
  }

  function handleModeChange(
    target: ValidWorkspaceTarget,
    tool: ApprovalTool,
    mode: ToolApprovalMode,
  ) {
    const current = configFor(target)
    if (current[tool].mode === mode) return
    const next = cloneToolApprovalConfig(current)
    next[tool].mode = mode
    next[tool].require_approval = mode === 'ask'
    enqueueConfigSave(target.target_id, next)
  }

  function draftKey(targetId: string, tool: ApprovalTool, kind: RuleKind): string {
    return `${targetId}:${tool}:${kind}`
  }

  function fieldId(targetId: string, tool: ApprovalTool, kind: RuleKind): string {
    return `tool-approval-${targetId}-${tool}-${kind}`
  }

  function ruleTextValue(target: ValidWorkspaceTarget, tool: ApprovalTool, kind: RuleKind): string {
    const key = draftKey(target.target_id, tool, kind)
    if (Object.hasOwn(ruleDrafts, key)) {
      return ruleDrafts[key]!
    }
    return formatToolApprovalRules(readCommittedRules(configFor(target), tool, kind))
  }

  function handleRuleDraftChange(
    target: ValidWorkspaceTarget,
    tool: ApprovalTool,
    kind: RuleKind,
    value: string,
  ) {
    const key = draftKey(target.target_id, tool, kind)
    setRuleDrafts((prev) => ({ ...prev, [key]: value }))
  }

  function handleCommitRuleDraft(
    target: ValidWorkspaceTarget,
    tool: ApprovalTool,
    kind: RuleKind,
  ) {
    const key = draftKey(target.target_id, tool, kind)
    if (!Object.hasOwn(ruleDrafts, key)) return
    const raw = ruleDrafts[key] ?? ''
    const rules = parseToolApprovalRules(raw)
    const current = configFor(target)
    const next = cloneToolApprovalConfig(current)

    if (tool === 'exec') {
      if (kind === 'bypass') next.exec.bypass_commands = rules
      else next.exec.force_review_commands = rules
    } else if (kind === 'bypass') {
      next[tool].bypass_globs = rules
    } else {
      next[tool].force_review_globs = rules
    }

    setRuleDrafts((prev) => {
      if (!Object.hasOwn(prev, key)) return prev
      const copy = { ...prev }
      delete copy[key]
      return copy
    })

    if (!toolApprovalConfigsEqual(next, current)) {
      enqueueConfigSave(target.target_id, next)
    }
  }

  const { ref: sectionTargetRef, targetProps: sectionTargetProps } = useUiTarget<HTMLDivElement>(
    'bot.advanced.tool-approval',
    {
      absolute: true,
    },
  )
  useTargetPendingBarrier(targetsQuery.isLoading && !targetsQuery.data, 'bot.advanced')

  if (targetsQuery.isLoading && !targetsQuery.data) {
    return (
      <div ref={sectionTargetRef} {...sectionTargetProps}>
        <SettingsSection title={m.bots_toolApproval_title()}>
          <InlineLoadingRow surface="card-row">{m.bots_toolApproval_loading()}</InlineLoadingRow>
        </SettingsSection>
      </div>
    )
  }

  if (targetsQuery.isError && !targetsQuery.data) {
    return (
      <div ref={sectionTargetRef} {...sectionTargetProps}>
        <SettingsSection title={m.bots_toolApproval_title()}>
          <SettingsRow
            first
            stack="sm"
            label={m.bots_toolApproval_loadFailed()}
            description={
              <span className="space-y-1">
                <span className="block">{m.bots_toolApproval_loadFailedDescription()}</span>
                <ErrorCorrelation error={targetsQuery.error} compact />
              </span>
            }
          >
            <Button
              variant="secondary"
              size="xs"
              className="w-full @[420px]/settings-card:w-auto"
              onClick={() => {
                void targetsQuery.refetch()
              }}
            >
              {m.runtimes_retry()}
            </Button>
          </SettingsRow>
        </SettingsSection>
      </div>
    )
  }

  if (validTargets.length === 0) {
    return (
      <div ref={sectionTargetRef} {...sectionTargetProps}>
        <SettingsSection title={m.bots_toolApproval_title()}>
          <SettingsRow first label={m.common_noData()} />
        </SettingsSection>
      </div>
    )
  }

  return (
    <div ref={sectionTargetRef} {...sectionTargetProps} className="space-y-3">
      {validTargets.map((target, targetIndex) => {
        const config = configFor(target)
        return (
          <SettingsSection
            key={target.target_id}
            title={targetIndex === 0 ? m.bots_toolApproval_title() : undefined}
            copyLinkTarget={targetIndex === 0 ? 'bot.advanced.tool-approval' : undefined}
            copyLinkLabel={m.v15_workspace_copyLink()}
            copiedLabel={m.v15_workspace_copied()}
          >
            <SettingsRow
              first
              label={
                validTargets.length > 1
                  ? targetDisplayName(target, { m })
                  : m.bots_toolApproval_enableTitle()
              }
              description={targetIndex === 0 ? m.bots_toolApproval_intro() : undefined}
            >
              <Switch
                checked={config.enabled}
                onCheckedChange={(checked) => handleToggleEnabled(target, checked)}
                aria-label={m.bots_toolApproval_enabled()}
              />
            </SettingsRow>

            {config.enabled &&
              APPROVAL_TOOLS.map((tool) => {
                const mode = config[tool].mode
                return (
                  <Fragment key={`${target.target_id}:${tool}`}>
                    <SettingsRow
                      stack="sm"
                      divider={mode !== 'ask'}
                      label={toolNameLabel(tool, m)}
                      description={toolDescriptionLabel(tool, m)}
                    >
                      <SegmentedControl
                        label={toolNameLabel(tool, m)}
                        size="sm"
                        className="w-full @[420px]/settings-card:w-auto"
                      >
                        {APPROVAL_MODES.map((option) => (
                          <SegmentedItem
                            key={option}
                            active={mode === option}
                            className="flex-1 @[420px]/settings-card:flex-none max-md:h-9"
                            onClick={() => handleModeChange(target, tool, option)}
                          >
                            {modeLabel(option, m)}
                          </SegmentedItem>
                        ))}
                      </SegmentedControl>
                    </SettingsRow>

                    {mode === 'ask' && (
                      <SettingsRow stack="always">
                        <div className="grid w-full grid-cols-1 gap-3 @[420px]/settings-card:grid-cols-2">
                          <FieldStack
                            label={m.bots_toolApproval_bypass()}
                            htmlFor={fieldId(target.target_id, tool, 'bypass')}
                          >
                            <Textarea
                              id={fieldId(target.target_id, tool, 'bypass')}
                              value={ruleTextValue(target, tool, 'bypass')}
                              placeholder={rulePlaceholder(tool, 'bypass', m)}
                              rows={4}
                              spellCheck={false}
                              className="font-mono"
                              onChange={(event) =>
                                handleRuleDraftChange(target, tool, 'bypass', event.target.value)
                              }
                              onBlur={() => handleCommitRuleDraft(target, tool, 'bypass')}
                            />
                          </FieldStack>

                          <FieldStack
                            label={m.bots_toolApproval_mustReview()}
                            htmlFor={fieldId(target.target_id, tool, 'force')}
                          >
                            <Textarea
                              id={fieldId(target.target_id, tool, 'force')}
                              value={ruleTextValue(target, tool, 'force')}
                              placeholder={rulePlaceholder(tool, 'force', m)}
                              rows={4}
                              spellCheck={false}
                              className="font-mono"
                              onChange={(event) =>
                                handleRuleDraftChange(target, tool, 'force', event.target.value)
                              }
                              onBlur={() => handleCommitRuleDraft(target, tool, 'force')}
                            />
                          </FieldStack>
                        </div>
                      </SettingsRow>
                    )}
                  </Fragment>
                )
              })}
          </SettingsSection>
        )
      })}
    </div>
  )
}
