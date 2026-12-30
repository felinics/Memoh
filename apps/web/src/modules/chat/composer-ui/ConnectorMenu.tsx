import { Plug, Settings } from 'lucide-react'
import { createContext, useContext, useRef, useState } from 'react'
import {
  BottomSheetActionItem,
  BottomSheetSeparator,
  MenuItem,
  MenuSeparator,
  SearchInput,
} from '@memohai/ui'
import {
  appAuthorizationTarget,
  appDisplayName,
  canAuthorizeAppConnector,
  useBotAppsQuery,
  useBotConnectorsQuery,
  useConnectorAppsQuery,
  useConnectorsCatalogQuery,
  useWorkspaceSessionKey,
  type AppAuthorizationTarget,
  type AppConnectorItem,
} from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import type { ConnectorCatalogEntry } from '@/shared/app-operations'
import { ProviderIcon } from '@/shared/icons'
import { useNearViewport } from '@/shared/markdown/viewport-observer'
import { useTargetOrchestrator } from '@/shared/targets'

export type ConnectorSelection =
  | { kind: 'install'; registryId: string; appId: string; type: string }
  | {
      kind: 'authorize'
      target: AppAuthorizationTarget
      installationId: string
      appName: string
      connector: AppConnectorItem
      catalog: ConnectorCatalogEntry
    }

export const ConnectorInstallContext = createContext<((app: ConnectorSelection) => void) | null>(null)

interface ConnectorMenuProps {
  botId: string
  teamId?: string
  mobile: boolean
  onClose: () => void
  onManage: () => void
}

function ConnectorMark({ icon, type }: { icon?: string; type: string }) {
  const ref = useRef<HTMLSpanElement>(null)
  const visible = useNearViewport(ref)
  return (
    <span ref={ref} className="grid size-4 place-items-center">
      <ProviderIcon icon={visible ? icon : undefined} className="size-4">
        <ProviderIcon icon={type} size={16}>
          <Plug size={16} strokeWidth={1.65} aria-hidden="true" />
        </ProviderIcon>
      </ProviderIcon>
    </span>
  )
}

export function useConnectorChoices({ botId, teamId, mobile, onClose, onManage }: ConnectorMenuProps, search: string, enabled = true) {
  const m = useMessages()
  const { locale } = useLocale()
  const select = useContext(ConnectorInstallContext)
  const scope = useWorkspaceSessionKey()
  const targets = useTargetOrchestrator()
  const catalog = useConnectorsCatalogQuery({ teamId, enabled })
  const connections = useBotConnectorsQuery(botId, { teamId, enabled })
  const installed = useBotAppsQuery(botId, { teamId, enabled })
  const available = useConnectorAppsQuery({ teamId, enabled })
  const queries = [catalog, connections, installed, available]
  const failed = queries.filter(query => query.isError && !query.data)
  const loading = queries.some(query => query.isPending)
  function manage() {
    // A draft at / has a selected Bot but no handle in its URL. Open that
    // Bot's workspace before asking the target to focus its connectors.
    if (!mobile) onClose()
    if (mobile || !targets) onManage()
    targets?.invokeTarget({ target: 'bot.apps.connectors' })
  }

  // An installed tool is not a service. Only the connector references of an
  // installed app can lead to an existing authorization or a pending setup.
  const installedRefs = (installed.data?.items ?? []).flatMap(app => {
    const installationId = app.installation_id
    if (!installationId) return []
    return (app.connectors ?? []).map(ref => ({ app, ref, installationId }))
  })
  const knownTypes = new Set(installedRefs.map(({ ref }) => ref.type))
  const connected = new Set<string>()
  for (const connection of connections.data?.items ?? []) {
    if (!connection.connector_type) continue
    knownTypes.add(connection.connector_type)
    if (connection.enabled && connection.status === 'active') connected.add(connection.connector_type)
  }

  const term = search.trim().toLowerCase()
  const rows = (catalog.data ?? []).flatMap(connector => {
    const type = connector.type
    if (!type) return []
    const name = connector.name?.trim() || type
    if (!`${name} ${type}`.toLowerCase().includes(term)) return []
    const existing = knownTypes.has(type)
    const active = connected.has(type)
    const refs = installedRefs.filter(({ ref }) => ref.type === type)
    const pending = !active && refs.length === 1 && canAuthorizeAppConnector(refs[0].ref)
      ? refs[0] : null
    const matches = existing ? [] : (available.data ?? []).filter(app =>
      app.connectors?.some(ref => ref.type === type))
    const disabled = !existing && (!matches.length || !select)
    // Multiple registries can provide the same service. Offer each match
    // explicitly rather than guessing the app ID from the connector type.
    return (matches.length ? matches : [null]).map(app => ({
      key: app ? `${type}/${app.registry_id}/${app.app_id}` : type,
      label: app && matches.length > 1
        ? `${name}, ${appDisplayName(app, locale)} (${app.registry_id})`
        : name,
      icon: connector.icon_url,
      type,
      disabled,
      rank: active ? 0 : existing ? 1 : disabled ? 3 : 2,
      hint: active ? m.connectors_status_active()
        : disabled ? m.connectors_status_unavailable()
          : existing && !pending ? m.supermarket_sidebar_manage() : m.connectors_connect(),
      onClick: () => {
        if (!select || (!app && !pending)) return manage()
        onClose()
        if (pending) {
          select({
            kind: 'authorize',
            target: appAuthorizationTarget(pending.app, scope),
            installationId: pending.installationId,
            appName: appDisplayName(pending.app, locale),
            connector: pending.ref,
            catalog: connector,
          })
        } else if (app) {
          select({ kind: 'install', registryId: app.registry_id, appId: app.app_id, type })
        }
      },
    }))
  }).sort((a, b) => a.rank - b.rank)

  return { rows, loading, failed, manage, term }
}

export function ConnectorMenu(props: ConnectorMenuProps) {
  const { mobile } = props
  const m = useMessages()
  const [search, setSearch] = useState('')
  const { rows, loading, failed, manage, term } = useConnectorChoices(props, search)
  const Item = mobile ? BottomSheetActionItem : MenuItem
  const Separator = mobile ? BottomSheetSeparator : MenuSeparator

  return (
    <>
      <SearchInput
        variant={mobile ? 'field' : 'menu'}
        className={mobile ? 'mx-4 mb-2 w-auto' : undefined}
        placeholder={m.common_search()}
        value={search}
        onValueChange={setSearch}
        onKeyDown={event => {
          if (event.key === 'Escape' || event.key === 'Tab' || event.key === 'ArrowDown' || event.key === 'ArrowUp') return
          event.stopPropagation()
          if (event.nativeEvent.isComposing) return
          if (event.key === 'Enter' && term && !failed.length && !loading && rows[0] && !rows[0].disabled) {
            event.preventDefault()
            rows[0].onClick()
          }
        }}
      />
      {!mobile && <MenuSeparator />}
      <div className={mobile ? 'max-h-[48dvh] overflow-y-auto overscroll-contain' : 'min-h-0 overflow-y-auto overscroll-contain'}>
        {failed.length ? (
          <Item
            {...(!mobile && { closeOnClick: false })}
            trailing={m.common_retry()}
            onClick={() => failed.forEach(query => void query.refetch())}
          >
            {m.connectors_loadFailed()}
          </Item>
        ) : loading || !rows.length ? (
          <div className="px-3 py-4 text-center text-[13px] text-ink-3">
            {loading ? m.common_loading() : term ? m.supermarket_noResults() : m.connectors_catalogEmptyTitle()}
          </div>
        ) : rows.map(row => (
          <Item
            key={row.key}
            className={mobile ? undefined : 'group/app h-9'}
            icon={<ConnectorMark icon={row.icon} type={row.type} />}
            trailing={!mobile && row.rank === 2 ? (
              <span className="opacity-0 group-hover/app:opacity-100 group-data-[highlighted]/app:opacity-100">
                {row.hint}
              </span>
            ) : row.hint}
            disabled={row.disabled}
            onClick={row.onClick}
          >
            {row.label}
          </Item>
        ))}
      </div>
      <Separator />
      <Item
        className="shrink-0"
        icon={<Settings size={mobile ? 19 : 16} strokeWidth={1.65} aria-hidden="true" />}
        onClick={manage}
      >
        {m.chat_manageConnectors()}
      </Item>
    </>
  )
}
