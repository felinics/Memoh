import { TenancyMode } from '@memoh/api-sdk';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { useI18n } from '#shared/i18n';
import { Badge, SettingsRow, SettingsSection, Spinner } from '#shared/ui';

export function AboutSection() {
  const { m } = useI18n();
  const siteMetaQuery = useSiteMetaQuery();
  const meta = siteMetaQuery.data;
  const capabilities = meta?.capabilities;

  const tenancyLabel =
    capabilities?.tenancyMode === TenancyMode.SINGLE
      ? m.about.singleTenant
      : capabilities?.tenancyMode === TenancyMode.MULTI
        ? m.about.multiTenant
        : '—';

  return (
    <div className="flex flex-col gap-6">
      <div className="flex items-center gap-3 px-2">
        <img src={memohLogoUrl} alt="" aria-hidden="true" className="size-10" />
        <div>
          <div className="text-[16px] font-semibold text-ink">{m.common.appName} 2.0</div>
          <div className="text-[12.5px] text-ink-3">{meta?.edition || '—'}</div>
        </div>
      </div>

      <SettingsSection title={m.about.siteSection}>
        {siteMetaQuery.isPending ? (
          <SettingsRow>
            <Spinner />
          </SettingsRow>
        ) : (
          <>
            <SettingsRow label={m.about.edition}>
              <Badge tone="accent">{meta?.edition || '—'}</Badge>
            </SettingsRow>
            <SettingsRow label={m.about.cellId}>
              <span className="font-mono text-[12.5px] text-ink-2">{meta?.cellId || '—'}</span>
            </SettingsRow>
            <SettingsRow label={m.about.tenancyMode}>
              <span className="text-[13px] text-ink-2">{tenancyLabel}</span>
            </SettingsRow>
            <SettingsRow label={m.about.authMethods} stack="sm">
              <div className="flex flex-wrap gap-1.5">
                {(capabilities?.authMethods ?? []).length > 0 ? (
                  capabilities?.authMethods.map((method) => (
                    <Badge key={method} tone="neutral">
                      {method}
                    </Badge>
                  ))
                ) : (
                  <span className="text-[13px] text-ink-3">—</span>
                )}
              </div>
            </SettingsRow>
            <SettingsRow label={m.about.supportedLocales} stack="sm">
              <div className="flex flex-wrap gap-1.5">
                {(meta?.supportedLocales ?? []).length > 0 ? (
                  meta?.supportedLocales.map((loc) => (
                    <Badge key={loc} tone="neutral">
                      {loc}
                    </Badge>
                  ))
                ) : (
                  <span className="text-[13px] text-ink-3">—</span>
                )}
              </div>
            </SettingsRow>
            <SettingsRow label={m.about.features} stack="sm">
              <div className="flex flex-wrap gap-1.5">
                {(capabilities?.features ?? []).length > 0 ? (
                  capabilities?.features.map((feat) => (
                    <Badge key={feat} tone="neutral">
                      {feat}
                    </Badge>
                  ))
                ) : (
                  <span className="text-[13px] text-ink-3">—</span>
                )}
              </div>
            </SettingsRow>
          </>
        )}
      </SettingsSection>
    </div>
  );
}
