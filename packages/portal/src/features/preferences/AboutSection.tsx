import { Badge, Button, SurfaceCard } from '@memoh/ui';
import { BookOpen, ExternalLink, MessageSquare } from 'lucide-react';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { formatEditionLabel } from '#shared/auth/labels';
import { useSiteMetaQuery } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';

const GITHUB_REPO = 'felinics/memoh';
const DOCS_URL = 'https://docs.memoh.ai';
const SEMVER_RELEASE_RE = /^v?\d+\.\d+/i;

function resolveReleaseVersion(rawRelease: string | undefined): string {
  const trimmed = rawRelease?.trim() ?? '';
  if (!trimmed || !SEMVER_RELEASE_RE.test(trimmed)) {
    return '';
  }
  return trimmed.startsWith('v') || trimmed.startsWith('V') ? `v${trimmed.slice(1)}` : `v${trimmed}`;
}

function openExternalUrl(href: string): void {
  if (typeof window === 'undefined') return;
  window.open(href, '_blank', 'noopener,noreferrer');
}

export function AboutSection() {
  const m = useMessages();
  const siteMetaQuery = useSiteMetaQuery();
  const meta = siteMetaQuery.data;

  const releaseVersion = resolveReleaseVersion(meta?.errorTracking?.release);
  const editionLabel = meta?.edition ? formatEditionLabel(meta.edition, m) : '';
  const versionBadge = releaseVersion || editionLabel;

  const resourceLinks = [
    {
      label: m.about_github(),
      href: `https://github.com/${GITHUB_REPO}`,
      icon: ExternalLink,
    },
    {
      label: m.about_docs(),
      href: DOCS_URL,
      icon: BookOpen,
    },
    {
      label: m.about_feedback(),
      href: `https://github.com/${GITHUB_REPO}/issues`,
      icon: MessageSquare,
    },
  ] as const;

  return (
    <div className="flex min-h-full flex-1 flex-col">
      <div className="mx-auto flex w-full max-w-[536px] flex-1 flex-col justify-center gap-3 pb-[4vh]">
        <SurfaceCard>
          <div className="flex items-center gap-4">
            <div className="flex size-14 shrink-0 items-center justify-center rounded-xl border border-line bg-page">
              <img src={memohLogoUrl} alt="" aria-hidden="true" data-sentry-unblock="" className="size-9 select-none" />
            </div>
            <div className="min-w-0 flex-1">
              <div className="flex flex-wrap items-center gap-2">
                <h4 data-sentry-unmask="" className="text-[16px] font-semibold text-ink">
                  {m.common_appName()}
                </h4>
                {versionBadge && (
                  <Badge
                    tone="neutral"
                    size="sm"
                    data-sentry-unmask=""
                    className={releaseVersion ? 'font-mono' : undefined}
                  >
                    {versionBadge}
                  </Badge>
                )}
              </div>
              <p data-sentry-unmask="" className="mt-0.5 text-[13px] leading-[18px] text-ink-3">
                {m.about_tagline()}
              </p>
            </div>
          </div>

          <p data-sentry-unmask="" className="mt-3 text-[13px] leading-[19px] text-ink-2">
            {m.about_description()}
          </p>

          <div className="mt-4 flex flex-wrap gap-2">
            {resourceLinks.map((link) => {
              const Icon = link.icon;
              return (
                <Button
                  key={link.href}
                  type="button"
                  variant="secondary"
                  size="sm"
                  data-sentry-unmask=""
                  leadingIcon={<Icon size={14} strokeWidth={1.65} aria-hidden="true" />}
                  onClick={() => openExternalUrl(link.href)}
                >
                  {link.label}
                </Button>
              );
            })}
          </div>
        </SurfaceCard>
      </div>

      <div className="flex shrink-0 flex-col items-center gap-1 pt-4 pb-2 text-center text-[11.5px] text-ink-3">
        <p data-sentry-unmask="">{m.about_license()}</p>
        {releaseVersion && editionLabel && (
          <p data-sentry-unmask="" className="font-mono">
            {editionLabel}
          </p>
        )}
      </div>
    </div>
  );
}
