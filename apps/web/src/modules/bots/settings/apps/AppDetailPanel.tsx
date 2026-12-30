import {
  Button,
  CalloutBanner,
  ExpandableSettingsRow,
  SettingsRow,
  SettingsSection,
  useCopyFeedback,
} from '@memohai/ui'
import { Check, Copy, Package } from 'lucide-react'
import { useState } from 'react'
import { toast } from 'sonner'
import {
  appDisplayDescription,
  appDisplayName,
  appKey,
  dependencyDisplayName,
  formatDependencyVersion,
  type AppConnectorItem,
  type AppDependencyItem,
  type AppItem,
  type DependencyItem,
  type DependencyWorkspaceState,
} from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import type { ConnectorCatalogEntry } from '@/shared/app-operations'
import { ErrorCorrelation } from '@/shared/errors'
import { SkillIcon } from '@/shared/icons'
import {
  appConnectorNeedsReauth,
  formatConnectorStatusLabel,
  resolveAppLastError,
  type AppRowAction,
  type DependencyMenuAction,
  type DependencyPrimaryAction,
} from './app-helpers'
import { AppConnectorRow } from './AppConnectorRow'
import { BotAppCard } from './BotAppCard'
import { DependencyRow } from './DependencyRow'

export interface AppDetailPanelProps {
  readonly item: AppItem
  readonly workspaceState?: DependencyWorkspaceState
  readonly busy?: boolean
  readonly ownsStream?: boolean
  readonly dependencyOwnsStream?: (depId: string) => boolean
  readonly connectorCatalog: ReadonlyMap<string, ConnectorCatalogEntry>
  readonly connectorsEnabled?: boolean
  readonly connectorPending: ReadonlySet<string>
  readonly onAction: (action: AppRowAction) => void
  readonly onDependencyPrimary: (dependency: DependencyItem, action: DependencyPrimaryAction) => void
  readonly onDependencyMenu: (dependency: DependencyItem, action: DependencyMenuAction) => void
  readonly onConnectorAuthorize: (connector: AppConnectorItem) => void
  readonly onConnectorReauthorize: (connector: AppConnectorItem) => void
  readonly onConnectorDisconnect: (connector: AppConnectorItem) => Promise<void> | void
  readonly onConnectorToggle: (connectionId: string, enabled: boolean) => void
}

export function AppDetailPanel({
  item,
  workspaceState,
  busy = false,
  ownsStream = false,
  dependencyOwnsStream = () => false,
  connectorCatalog,
  connectorsEnabled = false,
  connectorPending,
  onAction,
  onDependencyPrimary,
  onDependencyMenu,
  onConnectorAuthorize,
  onConnectorReauthorize,
  onConnectorDisconnect,
  onConnectorToggle,
}: AppDetailPanelProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const { copied, copy } = useCopyFeedback(1500)

  const diagKey = [
    appKey(item),
    item.installation_id ?? '',
    item.status ?? '',
    item.last_error ?? '',
    item.last_error_code ?? '',
  ].join('|')
  const [prevDiagKey, setPrevDiagKey] = useState(diagKey)
  const [errorDetailsOpen, setErrorDetailsOpen] = useState(false)

  if (diagKey !== prevDiagKey) {
    setPrevDiagKey(diagKey)
    setErrorDetailsOpen(false)
  }

  const name = appDisplayName(item, locale)
  const description = appDisplayDescription(item, locale)
  const discovered = item.status === 'discovered' || !item.installation_id
  const needsAttention = item.status === 'failed' || item.status === 'partial'
  const lastError = resolveAppLastError(item, m)

  const skills = item.skills ?? []
  const dependencies: readonly AppDependencyItem[] = item.dependencies ?? []
  const connectors: readonly AppConnectorItem[] = item.connectors ?? []

  // A single-tool app can be backed by the same package shown in its header.
  const onlyPackage = dependencies.length === 1 ? dependencies[0] : undefined
  const showVersionRow = Boolean(
    onlyPackage?.dependency && (
      (item.app_id && item.app_id === onlyPackage.id)
      || (name && name === dependencyDisplayName(onlyPackage.dependency, locale))
    ),
  )
  const packageVersion = formatDependencyVersion(onlyPackage?.dependency?.installed_version)
  const sameVersion = showVersionRow && packageVersion === formatDependencyVersion(item.version)
  const dependencyRows = dependencies.map((dep, index) => {
    const dependency = dep.dependency
    if (!dependency) {
      return (
        <SettingsRow
          key={dep.id ?? index}
          label={dep.id || m.bots_dependencies_confirm_dependency()}
          leading={<Package size={16} strokeWidth={1.65} aria-hidden />}
        >
          <span className="text-[13px] text-ink-2">{m.apps_dependency_unknown()}</span>
        </SettingsRow>
      )
    }

    return (
      <DependencyRow
        key={dep.id ?? index}
        item={dependency}
        versionRow={showVersionRow}
        appDescription={description}
        workspaceState={workspaceState}
        busy={busy}
        ownsStream={dependencyOwnsStream(dep.id ?? '')}
        shared={dep.shared}
        onPrimary={(action) => onDependencyPrimary(dependency, action)}
        onMenu={(action) => onDependencyMenu(dependency, action)}
      />
    )
  })

  async function handleCopyError() {
    if (!lastError) return
    const ok = await copy(lastError)
    if (ok) toast.success(m.common_copied())
    else toast.error(m.common_copyFailed())
  }

  return (
    <div className="space-y-6 md:space-y-7">
      <SettingsSection>
        <BotAppCard
          detail
          item={item}
          hideVersion={sameVersion}
          workspaceState={workspaceState}
          busy={busy}
          ownsStream={ownsStream}
          onAction={onAction}
        />
        {showVersionRow && dependencyRows}
      </SettingsSection>

      {needsAttention && (
        <div className="space-y-3">
          <CalloutBanner
            tone={item.status === 'failed' ? 'danger' : 'warning'}
            title={item.status === 'failed' ? m.apps_diagnostics_failed() : m.apps_diagnostics_partial()}
            description={
              item.status === 'failed' ? m.apps_progress_recoveryHint() : m.apps_diagnostics_partialHint()
            }
          />

          {lastError && (
            <SettingsSection>
              <ExpandableSettingsRow
                first
                open={errorDetailsOpen}
                onOpenChange={setErrorDetailsOpen}
                label={m.apps_diagnostics_errorDetails()}
              >
                <div className="space-y-2.5">
                  <div
                    role="region"
                    aria-label={m.apps_diagnostics_errorDetails()}
                    tabIndex={0}
                    className="max-h-64 min-w-0 overflow-auto rounded-xl border border-line bg-code p-3"
                  >
                    <pre className="m-0 font-mono text-[12px] leading-relaxed break-all whitespace-pre-wrap text-ink select-text">
                      {lastError}
                    </pre>
                    <ErrorCorrelation error={item} compact className="mt-2" />
                  </div>
                  <Button
                    type="button"
                    size="xs"
                    variant="secondary"
                    leadingIcon={
                      copied ? (
                        <Check
                          size={12.5}
                          strokeWidth={1.85}
                          className="text-status-ok"
                          aria-hidden="true"
                        />
                      ) : (
                        <Copy size={12.5} strokeWidth={1.7} aria-hidden="true" />
                      )
                    }
                    onClick={() => {
                      void handleCopyError()
                    }}
                  >
                    {copied ? m.common_copied() : m.apps_diagnostics_copyError()}
                  </Button>
                </div>
              </ExpandableSettingsRow>
            </SettingsSection>
          )}
        </div>
      )}

      {skills.length > 0 && (
        <SettingsSection
          title={m.apps_sections_skills()}
          copyLink={false}
          action={<span className="text-[12px] text-ink-3 tabular-nums">{skills.length}</span>}
        >
          {skills.map((skill, index) => (
            <SettingsRow
              key={skill.skill_id ?? skill.install_id ?? index}
              label={skill.name || skill.skill_id || m.supermarket_unnamedSkill()}
              description={skill.description}
              leading={
                <span className="flex size-8 items-center justify-center overflow-hidden rounded-lg bg-hover-soft">
                  <SkillIcon icon={skill.icon} />
                </span>
              }
            />
          ))}
        </SettingsSection>
      )}

      {!showVersionRow && dependencies.length > 0 && (
        <SettingsSection
          title={m.apps_sections_dependencies()}
          copyLink={false}
          action={<span className="text-[12px] text-ink-3 tabular-nums">{dependencies.length}</span>}
        >
          {dependencyRows}
        </SettingsSection>
      )}

      {connectors.length > 0 && (
        <SettingsSection
          title={m.apps_sections_connectors()}
          copyLink={false}
          action={<span className="text-[12px] text-ink-3 tabular-nums">{connectors.length}</span>}
        >
          {connectors.map((connector, index) => {
            const meta = connector.type ? connectorCatalog.get(connector.type) : undefined
            const displayName = meta?.name || connector.type || m.connectors_unknown()
            const linked = Boolean(connector.connection_id && connector.connector)
            const statusText = formatConnectorStatusLabel(connector.connector, { linked }, m)
            const connectionId = connector.connection_id ?? ''
            const needsReauth = appConnectorNeedsReauth(connector)

            return (
              <AppConnectorRow
                key={connectionId || connector.type || index}
                app={item}
                type={connector.type}
                name={displayName}
                status={
                  <>
                    {statusText}
                    {connector.required === false && ` (${m.apps_connector_optional()})`}
                  </>
                }
                error={connector.connector?.tool_discovery_error}
                disabled={!connectorsEnabled || (!linked && busy)}
                onAuthorize={!discovered && !linked ? () => onConnectorAuthorize(connector) : undefined}
                connection={!discovered && linked ? {
                  id: connectionId,
                  enabled: connector.connector?.enabled !== false,
                  pending: connectorPending,
                  needsReauth,
                  onReauthorize: needsReauth ? () => onConnectorReauthorize(connector) : undefined,
                  onToggle: (enabled) => onConnectorToggle(connectionId, enabled),
                  onDisconnect: () => onConnectorDisconnect(connector),
                } : undefined}
              />
            )
          })}
        </SettingsSection>
      )}
    </div>
  )
}
