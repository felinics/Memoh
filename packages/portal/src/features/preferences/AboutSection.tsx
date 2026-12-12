import { TenancyMode } from '@memoh/api-sdk';
import { Badge, SettingsRow, SettingsSection, Skeleton } from '@memoh/ui';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';

export function AboutSection() {
  const m = useMessages();
  const siteMetaQuery = useSiteMetaQuery();
  const meta = siteMetaQuery.data;
  const capabilities = meta?.capabilities;

  const tenancyLabel =
    capabilities?.tenancyMode === TenancyMode.SINGLE
      ? m.about_singleTenant()
      : capabilities?.tenancyMode === TenancyMode.MULTI
        ? m.about_multiTenant()
        : '—';

  return (
    <div className="flex flex-col gap-6">
      <div className="flex items-center gap-3.5 rounded-[var(--radius-card)] border border-card-border bg-surface p-4">
        <img
          src={memohLogoUrl}
          alt=""
          aria-hidden="true"
          data-sentry-unblock=""
          className="size-11 shrink-0 select-none"
        />
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2">
            <span data-sentry-unmask="" className="text-[16px] font-semibold tracking-[-0.015em] text-ink">
              {m.common_appName()} 2.0
            </span>
            {meta?.edition && <Badge tone="accent">{meta.edition}</Badge>}
          </div>
          <div className="mt-0.5 truncate font-mono text-[12px] text-ink-3">{meta?.cellId || '—'}</div>
        </div>
      </div>

      <SettingsSection title={m.about_siteSection()}>
        {siteMetaQuery.isPending ? (
          <>
            {[0, 1, 2].map((idx) => (
              <SettingsRow key={idx}>
                <div className="flex w-full items-center justify-between py-1">
                  <Skeleton className="h-4 w-24" />
                  <Skeleton className="h-4 w-32" />
                </div>
              </SettingsRow>
            ))}
          </>
        ) : (
          <>
            <SettingsRow label={<span data-sentry-unmask="">{m.about_edition()}</span>}>
              <Badge tone="accent">{meta?.edition || '—'}</Badge>
            </SettingsRow>
            <SettingsRow label={<span data-sentry-unmask="">{m.about_cellId()}</span>}>
              <span className="font-mono text-[12.5px] text-ink-2">{meta?.cellId || '—'}</span>
            </SettingsRow>
            <SettingsRow label={<span data-sentry-unmask="">{m.about_tenancyMode()}</span>}>
              <span data-sentry-unmask="" className="text-[13px] text-ink-2">
                {tenancyLabel}
              </span>
            </SettingsRow>
            <SettingsRow label={<span data-sentry-unmask="">{m.about_authMethods()}</span>} stack="sm">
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
            <SettingsRow label={<span data-sentry-unmask="">{m.about_supportedLocales()}</span>} stack="sm">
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
            <SettingsRow label={<span data-sentry-unmask="">{m.about_features()}</span>} stack="sm">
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
