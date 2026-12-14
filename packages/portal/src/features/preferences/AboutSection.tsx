import { TenancyMode } from '@memoh/api-sdk';
import { Badge, SettingsRow, SettingsSection, Skeleton } from '@memoh/ui';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { parseAuthCapabilities } from '#shared/auth/capabilities';
import { formatAuthMethodLabel, formatEditionLabel } from '#shared/auth/labels';
import { useSiteFeatureFormatter } from '#shared/auth/siteFeatureContext';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { SUPPORTED_LOCALES, useMessages } from '#shared/i18n';

const LOCALE_LABELS = new Map<string, string>(SUPPORTED_LOCALES.map((item) => [item.code.toLowerCase(), item.label]));

function formatLocaleTag(tag: string): string {
  const normalized = tag.trim();
  if (!normalized) return tag;
  const known = LOCALE_LABELS.get(normalized.toLowerCase());
  if (known) return known;
  try {
    const formatted = new Intl.DisplayNames([normalized], { type: 'language' }).of(normalized);
    if (formatted) return formatted;
  } catch {
    // Fall back to the raw locale tag when Intl.DisplayNames rejects an unrecognized code.
  }
  return normalized;
}

export function AboutSection() {
  const m = useMessages();
  const formatFeature = useSiteFeatureFormatter();
  const siteMetaQuery = useSiteMetaQuery();
  const meta = siteMetaQuery.data;
  const capabilities = meta?.capabilities;
  const authCaps = parseAuthCapabilities(capabilities, false);

  const tenancyLabel =
    capabilities?.tenancyMode === TenancyMode.SINGLE
      ? m.about_singleTenant()
      : capabilities?.tenancyMode === TenancyMode.MULTI
        ? m.about_multiTenant()
        : '—';

  const editionLabel = meta?.edition ? formatEditionLabel(meta.edition, m) : null;

  return (
    <div className="flex flex-col gap-6">
      <div className="flex items-center gap-3.5 rounded-[var(--radius-card)] border border-card-border bg-surface px-4 py-3.5">
        <img
          src={memohLogoUrl}
          alt=""
          aria-hidden="true"
          data-sentry-unblock=""
          className="size-10 shrink-0 select-none"
        />
        <div className="flex min-w-0 flex-1 items-center gap-2.5">
          <span data-sentry-unmask="" className="text-[16px] font-semibold tracking-[-0.015em] text-ink">
            {m.common_appName()} 2.0
          </span>
          {editionLabel && <Badge tone="accent">{editionLabel}</Badge>}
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
            <SettingsRow label={<span data-sentry-unmask="">{m.about_cellId()}</span>}>
              <span className="font-mono text-[12.5px] text-ink-2 select-text">{meta?.cellId || '—'}</span>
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
                      {formatAuthMethodLabel(method, m, authCaps.oauthProviderDisplayNames)}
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
                      {formatLocaleTag(loc)}
                    </Badge>
                  ))
                ) : (
                  <span className="text-[13px] text-ink-3">—</span>
                )}
              </div>
            </SettingsRow>
            <SettingsRow label={<span data-sentry-unmask="">{m.about_features()}</span>} stack="always">
              <div className="flex flex-wrap gap-1.5">
                {(capabilities?.features ?? []).length > 0 ? (
                  capabilities?.features.map((feat) => (
                    <Badge key={feat} tone="neutral">
                      {formatFeature(feat)}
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
