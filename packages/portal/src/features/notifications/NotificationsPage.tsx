import { useMessages } from '#shared/i18n';
import { NotificationsPanel, type NotificationsPanelProps } from './NotificationsPanel';

export type NotificationsPageProps = NotificationsPanelProps;

export function NotificationsPage({ resolveCategory, resolveChannel }: NotificationsPageProps = {}) {
  const m = useMessages();

  return (
    <div className="mx-auto flex w-full max-w-[820px] flex-col gap-5 px-4 py-8 sm:px-8">
      <h1 data-sentry-unmask="" className="text-[20px] font-medium tracking-[-0.02em] text-ink">
        {m.nav_notifications()}
      </h1>
      <NotificationsPanel resolveCategory={resolveCategory} resolveChannel={resolveChannel} />
    </div>
  );
}
