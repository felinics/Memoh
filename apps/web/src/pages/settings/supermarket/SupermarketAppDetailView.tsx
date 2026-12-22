import {
  Badge,
  Button,
  DetailPane,
  RowLabel,
  SettingsRow,
  SettingsSection,
  cn,
  useIsMobileViewport,
} from '@memohai/ui'
import { Download, ExternalLink, Package } from 'lucide-react'
import { useState } from 'react'
import {
  apiErrorStatus,
  appDisplayDescription,
  appDisplayName,
  categoryDisplayName,
  dependencyDisplayName,
  dependencyText,
  normalizeSupermarketAppDetail,
  useConnectorsCatalogQuery,
  useServerCapabilitiesQuery,
  useSupermarketAppDetailQuery,
  useSupermarketCategoriesQuery,
  useSupermarketRegistriesQuery,
  useWorkspaceDependenciesQuery,
  workspaceDependencyIconUrl,
} from '@/data'
import { getBrowserHost } from '@/infra/browser-host'
import { useLocale, useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import {
  AppConnectorIcon,
  SkillIcon,
  handleDarkIconLoad,
  useShouldInvertDarkIcon,
} from '@/shared/icons'
import { NativePanel, settings, useNativePanel } from '@/shared/settings/native-panel'
import { resolveSafeHttpHref } from './AppCard'
import { InstallAppDialog } from './InstallAppDialog'

export interface SupermarketAppDetailViewProps {
  readonly registryId: string
  readonly appId: string
  readonly revision?: string
  readonly defaultBotId?: string
  readonly onBack: () => void
  readonly onInstalled?: () => void
}

function DependencyIconBox({ digest }: { readonly digest?: string }) {
  const iconUrl = digest ? workspaceDependencyIconUrl(digest) : ''
  const shouldInvert = useShouldInvertDarkIcon(iconUrl || null)
  const [failed, setFailed] = useState(false)

  return (
    <div className="flex size-8 shrink-0 items-center justify-center overflow-hidden rounded-lg bg-hover-soft">
      {iconUrl && !failed ? (
        <img
          ref={(el) => {
            if (el?.complete) {
              queueMicrotask(() => {
                handleDarkIconLoad(el, true, iconUrl)
              })
            }
          }}
          src={iconUrl}
          alt=""
          aria-hidden="true"
          onLoad={(event) => handleDarkIconLoad(event.currentTarget, true, iconUrl)}
          onError={() => setFailed(true)}
          className={cn('size-5 object-contain [color-scheme:light]', shouldInvert && 'dark:invert')}
        />
      ) : (
        <Package size={16} strokeWidth={1.65} className="text-ink-3" aria-hidden="true" />
      )}
    </div>
  )
}

function InfoItem({
  label,
  value,
  href,
  mono = false,
}: {
  readonly label: string
  readonly value: string
  readonly href?: string
  readonly mono?: boolean
}) {
  const safeHref = resolveSafeHttpHref(href)

  return (
    <SettingsRow
      onClick={safeHref ? () => void getBrowserHost().openExternal(safeHref).catch(() => {}) : undefined}
    >
      <span className="shrink-0">{label}</span>
      <span className="flex min-w-0 items-center gap-2 text-ink-2">
        <span className={cn('truncate', mono && 'font-mono')} title={value}>{value}</span>
        {safeHref && (
          <ExternalLink size={14} strokeWidth={1.75} className="shrink-0 text-ink-3" aria-hidden />
        )}
      </span>
    </SettingsRow>
  )
}

export function SupermarketAppDetailView({
  registryId,
  appId,
  revision,
  defaultBotId,
  onBack,
  onInstalled,
}: SupermarketAppDetailViewProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const isMobile = useIsMobileViewport()
  const native = useNativePanel()
  const [installDialogOpen, setInstallDialogOpen] = useState(false)

  const appDetailQuery = useSupermarketAppDetailQuery(registryId, appId, { revision })
  const registriesQuery = useSupermarketRegistriesQuery()
  const categoriesQuery = useSupermarketCategoriesQuery()
  const capabilitiesQuery = useServerCapabilitiesQuery()

  const pkg = appDetailQuery.isSuccess ? normalizeSupermarketAppDetail(appDetailQuery.data) : null
  const loadFailed = appDetailQuery.isError && apiErrorStatus(appDetailQuery.error) !== 404
  const skills = pkg?.skills ?? []
  const dependencies = pkg?.dependencies ?? []
  const connectors = pkg?.connectors ?? []
  const revisionShort = (pkg?.revision ?? '').slice(0, 12)
  const connectorsEnabled = capabilitiesQuery.data?.connectors === true

  const dependenciesQuery = useWorkspaceDependenciesQuery({
    enabled: dependencies.length > 0,
  })
  const connectorsCatalogQuery = useConnectorsCatalogQuery({
    enabled: connectorsEnabled && connectors.length > 0,
  })

  const registryName =
    (registriesQuery.data?.data ?? []).find((item) => item.id === registryId)?.name || registryId

  const categoryMatch = pkg
    ? (categoriesQuery.data?.data ?? []).find((item) => item.id === pkg.category)
    : undefined
  const categoryLabel = pkg
    ? categoryDisplayName(categoryMatch, pkg.category_name ?? '', locale)
    : ''

  const dependencyCatalog = new Map(
    (dependenciesQuery.data?.items ?? []).map((item) => [item.id ?? '', item]),
  )
  const dependencyRows = dependencies.map((id) => ({
    id,
    summary: dependencyCatalog.get(id),
  }))

  const dependencyFallback = dependenciesQuery.isLoading
    ? m.supermarket_dependencyPending()
    : dependenciesQuery.isError
      ? m.supermarket_dependenciesLoadError()
      : m.supermarket_dependencyUnavailable()

  const connectorCatalog = new Map(
    (connectorsCatalogQuery.data ?? [])
      .filter((item): item is typeof item & { type: string } => Boolean(item.type))
      .map((item) => [item.type, item]),
  )

  const name = pkg ? appDisplayName(pkg, locale) : ''
  const description = pkg ? appDisplayDescription(pkg, locale) : ''
  const tags = pkg?.tags?.filter((tag) =>
    tag !== pkg.category && tag !== pkg.app_id && tag.toLowerCase() !== name.toLowerCase(),
  ) ?? []
  const onlyPackage = dependencyRows.length === 1 ? dependencyRows[0] : undefined
  const includesOwnPackage = Boolean(
    onlyPackage?.summary && !dependenciesQuery.isError &&
    dependencyDisplayName(onlyPackage.summary, locale).toLowerCase() === name.toLowerCase(),
  )
  const subtitle = pkg
    ? Array.from(new Set([pkg.author?.name, registryName || pkg.registry_id].filter(Boolean))).join(', ')
    : ''

  if (native) {
    const page = `supermarket/app/${registryId}/${appId}`
    if (!pkg) {
      return (
        <NativePanel name={page} onBack={onBack} loading={appDetailQuery.isPending} groups={[
          !appDetailQuery.isPending && settings.group(undefined,
            settings.info(loadFailed ? m.supermarket_loadError() : m.supermarket_appNotFound()),
            loadFailed && settings.action('retry', m.common_retry(), () => void appDetailQuery.refetch(),
              { disabled: appDetailQuery.isFetching })),
        ]} />
      )
    }
    function link(id: string, label: string, url: string) {
      const href = resolveSafeHttpHref(url)
      return href
        ? settings.action(id, label, () => void getBrowserHost().openExternal(href), { tone: 'link', description: url })
        : settings.info(label, url)
    }
    return (
      <InstallAppDialog
        open={installDialogOpen}
        onOpenChange={setInstallDialogOpen}
        pkg={pkg}
        defaultBotId={defaultBotId}
        lockBot={Boolean(defaultBotId && onInstalled)}
        onInstalled={onInstalled}
      >
        <NativePanel
          name={page}
          title={name}
          onBack={onBack}
          groups={[
            settings.group(undefined,
              settings.info(name, subtitle, { value: pkg.version }),
              settings.info(description || m.supermarket_noDescription(), tags.join(', ')),
              includesOwnPackage && settings.info(m.supermarket_sharedPackage({ name })),
              settings.action('install', onInstalled && defaultBotId ? m.supermarket_install() : m.supermarket_installToBot(),
                () => setInstallDialogOpen(true), { tone: 'primary' })),
            settings.group(m.apps_sections_skills(), ...skills.map(skill =>
              settings.info(skill.name || skill.skill_id || m.supermarket_unnamedSkill(), skill.description))),
            dependencyRows.length > 0 && settings.group(m.apps_sections_dependencies(),
              settings.info(m.supermarket_dependenciesHint()),
              dependenciesQuery.isError && settings.action('retry', m.common_retry(), () => void dependenciesQuery.refetch()),
              ...dependencyRows.map(({ summary, id }) => settings.info(
                summary ? dependencyDisplayName(summary, locale) : id,
                summary ? dependencyText(summary, 'description', locale) || dependencyFallback : dependencyFallback))),
            connectors.length > 0 && settings.group(m.apps_sections_connectors(),
              settings.info(connectorsEnabled ? m.supermarket_connectorsHint() : m.supermarket_connectorsUnavailableHint()),
              ...connectors.map(connector => {
                const catalog = connectorCatalog.get(connector.type)
                return settings.info(catalog?.name || connector.type, catalog?.description,
                  { value: connector.required ? undefined : m.apps_connector_optional() })
              })),
            settings.group(m.supermarket_information(),
              settings.info(m.supermarket_category(), categoryLabel || m.common_none()),
              settings.info(m.supermarket_registry(), registryName || pkg.registry_id),
              settings.info(m.supermarket_author(), pkg.author?.name || m.common_none()),
              settings.info(m.supermarket_license(), pkg.license || m.common_none()),
              settings.info(m.supermarket_revision(), revisionShort || m.common_none()),
              pkg.homepage ? link('home', m.supermarket_homepage(), pkg.homepage) : null,
              pkg.repository && pkg.repository !== pkg.homepage
                ? link('repo', m.supermarket_repository(), pkg.repository) : null),
          ]}
        />
      </InstallAppDialog>
    )
  }

  return (
    <DetailPane
      backLabel={onInstalled ? m.common_back() : m.sidebar_supermarket()}
      title={isMobile ? m.sidebar_supermarket() : undefined}
      loading={appDetailQuery.isPending}
      onBack={onBack}
    >
      {!pkg ? (
        <div className="flex flex-col items-center justify-center gap-3 py-16 text-center">
          <p className="text-[14px] font-medium text-ink">
            {loadFailed ? m.supermarket_loadError() : m.supermarket_appNotFound()}
          </p>
          {loadFailed && (
            <Button
              type="button"
              variant="secondary"
              size="xs"
              disabled={appDetailQuery.isFetching}
              onClick={() => void appDetailQuery.refetch()}
            >
              {m.common_retry()}
            </Button>
          )}
          {appDetailQuery.error && <ErrorCorrelation error={appDetailQuery.error} compact />}
        </div>
      ) : (
        <div className="space-y-6 md:space-y-7">
          <SettingsSection>
            <SettingsRow stack="sm" summary>
              <div className="flex min-w-0 flex-1 items-center gap-3">
                <span className="grid size-8 shrink-0 place-items-center overflow-hidden rounded-lg bg-hover-soft">
                  <SkillIcon icon={pkg.icon} variant="card" />
                </span>
                <RowLabel
                  text={<span className="wrap-anywhere">{name}</span>}
                  sub={subtitle}
                />
              </div>
              <Button
                type="button"
                variant="primary"
                size="sm"
                leadingIcon={<Download size={14} strokeWidth={1.75} aria-hidden />}
                onClick={() => setInstallDialogOpen(true)}
              >
                {onInstalled && defaultBotId ? m.supermarket_install() : m.supermarket_installToBot()}
              </Button>
            </SettingsRow>
            <div className="space-y-3 px-3.5 pb-3.5 max-md:px-4">
              <p className="text-[13px] leading-5 wrap-anywhere text-ink-2">
                {description || m.supermarket_noDescription()}
              </p>
              {includesOwnPackage && (
                <p className="text-[13px] leading-5 text-ink-2">
                  {m.supermarket_sharedPackage({ name })}
                </p>
              )}
              {tags.length > 0 && (
                <div className="flex flex-wrap gap-1.5">
                  {tags.map((tag) => (
                    <Badge key={tag} variant="neutral" size="xs">{tag}</Badge>
                  ))}
                </div>
              )}
            </div>
          </SettingsSection>

          {skills.length > 0 && (
            <SettingsSection
              title={m.apps_sections_skills()}
              action={<span className="text-[12px] text-ink-3 tabular-nums">{skills.length}</span>}
            >
              {skills.map((skill, index) => (
                <SettingsRow
                  key={skill.skill_id || `${skill.name || 'skill'}-${index}`}
                  label={skill.name || skill.skill_id || m.supermarket_unnamedSkill()}
                  description={skill.description}
                  className="wrap-anywhere"
                  leading={skill.icon && <SkillIcon icon={skill.icon} variant="card" />}
                />
              ))}
            </SettingsSection>
          )}

          {dependencies.length > 0 && !includesOwnPackage && (
            <SettingsSection
              title={m.apps_sections_dependencies()}
              description={m.supermarket_dependenciesHint()}
              action={dependenciesQuery.isError ? (
                <div className="flex items-center gap-2">
                  <Button
                    type="button"
                    variant="ghost"
                    size="xs"
                    loading={dependenciesQuery.isFetching}
                    onClick={() => void dependenciesQuery.refetch()}
                  >
                    {m.common_retry()}
                  </Button>
                  <ErrorCorrelation error={dependenciesQuery.error} compact />
                </div>
              ) : (
                <span className="text-[12px] text-ink-3 tabular-nums">{dependencies.length}</span>
              )}
            >
              {dependencyRows.map((dep) => {
                const digest = (dep.summary as { icon_digest?: string } | undefined)?.icon_digest
                return (
                  <SettingsRow
                    key={dep.id}
                    leading={<DependencyIconBox digest={digest} />}
                    label={dep.summary ? dependencyDisplayName(dep.summary, locale) : dep.id}
                    description={dep.summary
                      ? dependencyText(dep.summary, 'description', locale) || dependencyFallback
                      : dependencyFallback}
                    className="wrap-anywhere"
                  />
                )
              })}
            </SettingsSection>
          )}

          {connectors.length > 0 && (
            <SettingsSection
              title={m.apps_sections_connectors()}
              description={connectorsEnabled
                ? m.supermarket_connectorsHint()
                : m.supermarket_connectorsUnavailableHint()}
              action={<span className="text-[12px] text-ink-3 tabular-nums">{connectors.length}</span>}
            >
              {connectors.map((connector) => {
                const catalog = connectorCatalog.get(connector.type)
                return (
                  <SettingsRow
                    key={connector.type}
                    label={catalog?.name || connector.type}
                    description={catalog?.description}
                    leading={<AppConnectorIcon app={pkg} type={connector.type} />}
                    className="wrap-anywhere"
                  >
                    {!connector.required && (
                      <Badge variant="neutral" size="xs">
                        {m.apps_connector_optional()}
                      </Badge>
                    )}
                  </SettingsRow>
                )
              })}
            </SettingsSection>
          )}

          <SettingsSection title={m.supermarket_information()}>
            <InfoItem
              label={m.supermarket_version()}
              value={pkg.version || m.common_none()}
            />
            <InfoItem
              label={m.supermarket_category()}
              value={categoryLabel || m.common_none()}
            />
            <InfoItem
              label={m.supermarket_registry()}
              value={registryName || pkg.registry_id}
            />
            <InfoItem
              label={m.supermarket_author()}
              value={pkg.author?.name || m.common_none()}
            />
            <InfoItem
              label={m.supermarket_license()}
              value={pkg.license || m.common_none()}
            />
            <InfoItem
              label={m.supermarket_revision()}
              value={revisionShort || m.common_none()}
              mono
            />
            {pkg.homepage && (
              <InfoItem
                label={m.supermarket_homepage()}
                value={pkg.homepage}
                href={pkg.homepage}
              />
            )}
            {pkg.repository && pkg.repository !== pkg.homepage && (
              <InfoItem
                label={m.supermarket_repository()}
                value={pkg.repository}
                href={pkg.repository}
              />
            )}
          </SettingsSection>

          <InstallAppDialog
            open={installDialogOpen}
            onOpenChange={setInstallDialogOpen}
            pkg={pkg}
            defaultBotId={defaultBotId}
            lockBot={Boolean(defaultBotId && onInstalled)}
            onInstalled={onInstalled}
          />
        </div>
      )}
    </DetailPane>
  )
}
