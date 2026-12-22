import { useRef, useState } from 'react'
import { ChevronRight } from 'lucide-react'
import { toast } from 'sonner'
import {
  Badge,
  Button,
  CalloutBanner,
  CodePanel,
  ConfirmPopover,
  DetailSubView,
  InlineLoadingRow,
  SearchInput,
  RowLabel,
  SettingsRow,
  SettingsRowLink,
  SettingsSection,
  Switch,
  TargetScope,
} from '@memohai/ui'
import {
  appDisplayName,
  useBotAppsQuery,
  useContainerSkillActionMutation,
  useContainerSkillsQuery,
  useDeleteContainerSkillMutation,
} from '@/data'
import { getMessages, useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { TargetLinkedText, useTargetOrchestrator } from '@/shared/targets'
import { SectionToolbar } from './BotSectionNav'
import type { BotSettingsSectionId } from './types'

export interface SkillsSettingsPanelProps {
  readonly botId: string
  readonly teamId?: string
  readonly onBrowse: () => void
  readonly onNavigateSettings?: (section: BotSettingsSectionId) => void
}

type SkillSourceCategory = 'builtin' | 'app' | 'workspace'

function resolveSkillSourceCategory(skill: {
  source_kind?: string
  app_id?: string
  editable?: boolean
}): SkillSourceCategory {
  if (skill.source_kind === 'registry' || skill.app_id) return 'app'
  // Managed workspace paths include both built-in and user-created skills.
  return skill.editable === false ? 'builtin' : 'workspace'
}

export function SkillsSettingsPanel({
  botId,
  teamId,
  onBrowse,
  onNavigateSettings,
}: SkillsSettingsPanelProps) {
  const m = useMessages()
  const targetOrchestrator = useTargetOrchestrator()
  const top = useRef<HTMLDivElement>(null)
  const [search, setSearch] = useState('')
  const [selectedSkillKey, setSelectedSkillKey] = useState<string | null>(null)
  const [togglingPaths, setTogglingPaths] = useState<Record<string, boolean>>({})
  const [removingPaths, setRemovingPaths] = useState<Record<string, boolean>>({})

  const skillsQuery = useContainerSkillsQuery(botId, { teamId })
  const skillAction = useContainerSkillActionMutation()
  const deleteSkill = useDeleteContainerSkillMutation()

  const installed = (skillsQuery.data?.skills ?? []).map((skill, index) => {
    const sourcePath = skill.source_path || ''
    const category = resolveSkillSourceCategory(skill)
    const state = skill.state?.trim().toLowerCase()
    const title = skill.name || skill.skill_id || m.supermarket_unnamedSkill()
    const canToggle = Boolean(sourcePath) && category !== 'app'
    return {
      skill,
      key: sourcePath || skill.skill_id || skill.name || String(index),
      title,
      sourcePath,
      category,
      canToggle,
      disabled: state === 'disabled',
      shadowed: state === 'shadowed',
      busy: Boolean(togglingPaths[sourcePath] || removingPaths[sourcePath]),
    }
  })
  const selected = installed.find(({ key }) => key === selectedSkillKey)
  const appsQuery = useBotAppsQuery(botId, { teamId, enabled: Boolean(selected?.skill.app_id) })

  async function handleToggleSkill(sourcePath: string, enable: boolean) {
    setTogglingPaths((prev) => ({ ...prev, [sourcePath]: true }))
    try {
      await skillAction.mutateAsync({
        botId,
        teamId,
        body: {
          action: enable ? 'enable' : 'disable',
          target_path: sourcePath,
        },
      })
    } catch (error) {
      toastApiError(error)
    } finally {
      setTogglingPaths((prev) => {
        const next = { ...prev }
        delete next[sourcePath]
        return next
      })
    }
  }

  async function handleRemove(sourcePath: string) {
    setRemovingPaths((prev) => ({ ...prev, [sourcePath]: true }))
    try {
      await deleteSkill.mutateAsync({
        botId,
        teamId,
        body: { source_paths: [sourcePath] },
      })
      setSelectedSkillKey((current) => current === sourcePath ? null : current)
      toast.success(getMessages().common_deleteSuccess())
    } catch (error) {
      toastApiError(error)
    } finally {
      setRemovingPaths((prev) => {
        const next = { ...prev }
        delete next[sourcePath]
        return next
      })
    }
  }

  function renderSwitch(row: (typeof installed)[number]) {
    if (!row.canToggle) {
      return row.disabled ? <Badge variant="neutral" size="xs">{m.common_disabled()}</Badge> : null
    }
    return (
      <Switch
        aria-label={row.title}
        checked={!row.disabled}
        disabled={row.busy}
        onCheckedChange={(checked) => void handleToggleSkill(row.sourcePath, checked)}
      />
    )
  }

  function openApps() {
    setSelectedSkillKey(null)
    if (targetOrchestrator) {
      targetOrchestrator.invokeTarget({ target: 'bot.apps.installed' })
      return
    }
    onNavigateSettings?.('apps')
  }

  if (selected) {
    const { skill, title, sourcePath, category } = selected
    const app = skill.app_id && appsQuery.data?.items?.find((item) => item.app_id === skill.app_id)
    const isApp = category === 'app'
    const sourceName = {
      app: app ? appDisplayName(app) : skill.app_id || m.supermarket_app(),
      builtin: m.bots_skills_builtin(),
      workspace: m.bots_tabs_container(),
    }[category]
    const readOnlyDescription = isApp ? m.errors_skill_registry_read_only() : m.errors_skill_builtin_read_only()
    const markdown = skill.raw?.trim() || skill.content?.trim()
    const canOpenApp = isApp && Boolean(targetOrchestrator || onNavigateSettings)

    return (
      <TargetScope prefix="bot.skills">
        <DetailSubView
          backLabel={m.common_back()}
          onBack={() => setSelectedSkillKey(null)}
          contentClassName="space-y-5"
          actions={sourcePath && skill.deletable !== false && (
            <ConfirmPopover
              title={m.apps_action_remove()}
              description={title}
              confirmLabel={m.apps_action_remove()}
              destructive
              loading={Boolean(removingPaths[sourcePath])}
              disabled={selected.busy}
              onConfirm={() => handleRemove(sourcePath)}
            >
              <Button type="button" variant="danger" size="sm" disabled={selected.busy}>
                {m.apps_action_remove()}
              </Button>
            </ConfirmPopover>
          )}
        >
          <SettingsSection>
            <SettingsRow label={title} description={skill.description} className="wrap-anywhere">
              {renderSwitch(selected)}
            </SettingsRow>
            <SettingsRow
              label={m.bots_skills_source()}
              description={skill.editable === false ? readOnlyDescription : undefined}
              onClick={canOpenApp ? openApps : undefined}
            >
              <span className="flex max-w-48 items-center gap-2 text-ink-2 max-md:max-w-32">
                <span className="truncate" title={sourceName}>{sourceName}</span>
                {canOpenApp && (
                  <ChevronRight size={14} strokeWidth={1.75} className="shrink-0" aria-hidden="true" />
                )}
              </span>
            </SettingsRow>
            {sourcePath && (
              <SettingsRow
                label={m.bots_skills_path()}
                description={<code className="break-all select-text">{sourcePath}</code>}
              />
            )}
          </SettingsSection>
          {selected.shadowed && (
            <CalloutBanner
              tone="warning"
              title={m.common_inactive()}
              description={
                <TargetLinkedText
                  text={skill.shadowed_by
                    ? `${m.errors_slash_skill_ambiguous()} (${skill.shadowed_by})`
                    : m.errors_slash_skill_ambiguous()}
                  rules={[{
                    phrase: m.targets_inlinePhrase_botSkills(),
                    target: 'bot.skills.skills',
                    onBeforeNavigate: () => setSelectedSkillKey(null),
                  }]}
                />
              }
            />
          )}
          {markdown && <CodePanel code={markdown} maxHeight="max-h-[300px]" />}
        </DetailSubView>
      </TargetScope>
    )
  }

  const query = search.trim().toLowerCase()
  const filtered = installed.filter(({ skill }) => !query || [
    skill.name, skill.skill_id, skill.description, skill.source_path,
  ].join(' ').toLowerCase().includes(query))

  return (
    <TargetScope prefix="bot.skills">
      <div ref={top} className="flex flex-col gap-5">
        <SectionToolbar>
          <Button
            type="button"
            size="sm"
            variant="secondary"
            trailingIcon={<ChevronRight size={14} strokeWidth={1.75} aria-hidden="true" />}
            onClick={() => onBrowse()}
          >
            {m.bots_skills_browse()}
          </Button>
        </SectionToolbar>
        {installed.length > 0 && (
          <SearchInput
            value={search}
            onValueChange={setSearch}
            aria-label={m.common_search()}
            placeholder={m.common_search()}
          />
        )}
        <SettingsSection
          title={m.supermarket_sidebar_installed()}
          target="skills"
          copyLinkLabel={m.v15_workspace_copyLink()}
          copiedLabel={m.v15_workspace_copied()}
          dividerInset="0.875rem"
        >
          {skillsQuery.isLoading ? (
            <InlineLoadingRow surface="card-row">{m.common_loading()}</InlineLoadingRow>
          ) : skillsQuery.isError ? (
            <div className="p-3">
              <CalloutBanner
                tone="danger"
                title={m.common_loadFailed()}
                description={formatLocalizedApiError(skillsQuery.error, undefined, { m }).message}
                details={<ErrorCorrelation error={skillsQuery.error} compact />}
                action={
                  <Button type="button" variant="secondary" size="xs" onClick={() => void skillsQuery.refetch()}>
                    {m.common_retry()}
                  </Button>
                }
              />
            </div>
          ) : filtered.length === 0 ? (
            <SettingsRow label={installed.length === 0 ? m.chat_skillsEmpty() : m.supermarket_noResults()} />
          ) : (
            filtered.map((row) => (
              <SettingsRow key={row.key} first summary>
                <SettingsRowLink
                  label={row.title}
                  onClick={() => {
                    top.current?.scrollIntoView({ block: 'start' })
                    setSelectedSkillKey(row.key)
                  }}
                >
                  <RowLabel
                    text={
                      <span className="flex items-center gap-2">
                        <span className="truncate">{row.title}</span>
                        {row.shadowed ? (
                          <Badge variant="warning" size="xs" title={row.skill.shadowed_by}>
                            {m.common_inactive()}
                          </Badge>
                        ) : row.disabled && !row.canToggle ? (
                          <Badge variant="neutral" size="xs">{m.common_disabled()}</Badge>
                        ) : null}
                      </span>
                    }
                    sub={row.skill.description && (
                      <span className="line-clamp-1 wrap-anywhere">{row.skill.description}</span>
                    )}
                  />
                </SettingsRowLink>
                {row.canToggle ? (
                  <div className="relative shrink-0">{renderSwitch(row)}</div>
                ) : (
                  <ChevronRight size={14} strokeWidth={1.75} className="pointer-events-none relative text-ink-3" aria-hidden="true" />
                )}
              </SettingsRow>
            ))
          )}
        </SettingsSection>
      </div>
    </TargetScope>
  )
}
