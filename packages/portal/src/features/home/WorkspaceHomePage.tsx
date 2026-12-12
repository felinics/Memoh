import { ArrowRight, Bell, CircleUserRound, Sparkles, Users } from 'lucide-react';
import { useNavigate } from 'react-router';
import { useCurrentTeamQuery, useMeQuery, useSiteMetaQuery, useUnreadCountQuery } from '#shared/auth/useAuth';
import { isExtensionAllowed, usePortalExtensions } from '#shared/extensions/types';
import { useI18n } from '#shared/i18n';
import { formatCount } from '#shared/lib/format';
import { Badge, SurfaceCard } from '#shared/ui';

export function WorkspaceHomePage() {
  const { m, locale } = useI18n();
  const navigate = useNavigate();
  const extensions = usePortalExtensions();

  const siteMetaQuery = useSiteMetaQuery();
  const meQuery = useMeQuery();
  const currentTeamQuery = useCurrentTeamQuery();
  const unreadQuery = useUnreadCountQuery();

  const capabilities = siteMetaQuery.data?.capabilities;
  const user = meQuery.data?.user;
  const team = currentTeamQuery.data?.team;
  const myRole = currentTeamQuery.data?.myRole;
  const unreadText = formatCount(unreadQuery.data?.unreadCount);

  const visibleWidgets = extensions.homeWidgets.filter((widget) => isExtensionAllowed(widget, capabilities, myRole));
  const visiblePluginEntries = extensions.homeQuickEntries.filter((entry) =>
    isExtensionAllowed(entry, capabilities, myRole),
  );

  const quickEntries = [
    {
      id: 'team',
      title: m.nav.team,
      description: team ? `${team.displayName || team.slug}${myRole ? ` · ${myRole}` : ''}` : m.nav.noTeam,
      icon: Users,
      onClick: () => void navigate('/settings/team'),
    },
    ...visiblePluginEntries.map((entry) => ({
      id: entry.id,
      title: entry.getTitle(locale),
      description: entry.getDescription(locale),
      icon: entry.icon,
      onClick: () => void navigate(entry.to),
    })),
    {
      id: 'notifications',
      title: m.nav.notifications,
      description: `${m.home.unreadNotifications}: ${unreadText}`,
      icon: Bell,
      onClick: () => void navigate('/notifications'),
    },
    {
      id: 'account',
      title: m.nav.account,
      description: user?.email ?? '',
      icon: CircleUserRound,
      onClick: () => void navigate('/settings/account'),
    },
  ];

  return (
    <div className="mx-auto flex w-full max-w-[960px] flex-col gap-6 px-4 py-8 sm:px-8 sm:py-10">
      <section className="flex flex-col gap-2">
        <div className="flex flex-wrap items-center gap-2">
          <h1 className="text-[22px] font-medium tracking-[-0.02em] text-ink">{m.home.stageTitle}</h1>
          {team && <Badge tone="neutral">{team.displayName || team.slug}</Badge>}
        </div>
        <p className="max-w-[640px] text-[13.5px] leading-relaxed text-ink-2">{m.home.stageSubtitle}</p>
      </section>

      <section className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <SurfaceCard className="p-4">
          <div className="text-[12px] text-ink-3">{m.home.currentTeam}</div>
          <div className="mt-1.5 truncate text-[16px] font-medium text-ink">
            {team?.displayName || team?.slug || '—'}
          </div>
          {myRole && <div className="mt-1 text-[12px] text-ink-3">{myRole}</div>}
        </SurfaceCard>

        {visibleWidgets.map((widget) => {
          const Widget = widget.Component;
          return <Widget key={widget.id} />;
        })}

        <SurfaceCard className="p-4">
          <div className="text-[12px] text-ink-3">{m.home.unreadNotifications}</div>
          <div className="mt-1.5 text-[16px] font-medium text-ink">{unreadText}</div>
          <div className="mt-1 text-[12px] text-ink-3">{m.nav.notifications}</div>
        </SurfaceCard>
      </section>

      <section className="flex flex-col gap-3">
        <h2 className="text-[13px] font-medium text-ink-2">{m.home.quickEntries}</h2>
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-3">
          {quickEntries.map((entry) => {
            const Icon = entry.icon;
            return (
              <button
                key={entry.id}
                type="button"
                onClick={entry.onClick}
                className="group flex cursor-pointer items-start justify-between gap-3 rounded-[var(--radius-card)] border border-card-border bg-surface p-4 text-left transition-colors outline-none hover:bg-hover focus-visible:ring-2 focus-visible:ring-accent/40"
              >
                <div className="flex min-w-0 items-start gap-3">
                  <span className="mt-0.5 grid size-8 shrink-0 place-items-center rounded-[var(--radius-item)] bg-control text-ink-2">
                    <Icon size={16} strokeWidth={1.75} aria-hidden="true" />
                  </span>
                  <div className="min-w-0">
                    <div className="truncate text-[14px] font-medium text-ink">{entry.title}</div>
                    <div className="mt-0.5 line-clamp-2 text-[12.5px] text-ink-3">{entry.description}</div>
                  </div>
                </div>
                <ArrowRight
                  size={15}
                  className="mt-1 shrink-0 text-ink-3 transition-transform group-hover:translate-x-0.5 group-hover:text-ink"
                  aria-hidden="true"
                />
              </button>
            );
          })}
        </div>
      </section>

      <SurfaceCard className="flex items-start gap-3.5 border-dashed p-5">
        <span className="grid size-9 shrink-0 place-items-center rounded-[var(--radius-item)] bg-control text-ink-2">
          <Sparkles size={17} strokeWidth={1.75} aria-hidden="true" />
        </span>
        <div className="flex flex-col gap-1">
          <div className="text-[14px] font-medium text-ink">{m.home.agentPlaceholderTitle}</div>
          <p className="text-[13px] leading-relaxed text-ink-2">{m.home.agentPlaceholderDesc}</p>
        </div>
      </SurfaceCard>
    </div>
  );
}
