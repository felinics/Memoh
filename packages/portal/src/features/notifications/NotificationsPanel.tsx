import { OptOutPolicy, ReadStateFilter, Severity } from '@memoh/api-sdk';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Bell, CheckCheck, RotateCcw, Trash2 } from 'lucide-react';
import { useState } from 'react';
import { toast } from 'sonner';
import { notificationClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useI18n } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import {
  Badge,
  Button,
  CursorPagination,
  EmptyState,
  SectionAction,
  SegmentedTabs,
  SettingsRow,
  SettingsSection,
  Spinner,
  Switch,
} from '#shared/ui';

type NotificationTab = 'inbox' | 'preferences';

function severityTone(severity: Severity): 'neutral' | 'warning' | 'danger' | 'accent' {
  switch (severity) {
    case Severity.CRITICAL:
      return 'danger';
    case Severity.WARNING:
      return 'warning';
    case Severity.INFO:
      return 'accent';
    default:
      return 'neutral';
  }
}

export function NotificationsPanel() {
  const { m, locale } = useI18n();
  const queryClient = useQueryClient();
  const [tab, setTab] = useState<NotificationTab>('inbox');
  const [pageToken, setPageToken] = useState('');

  const inboxQuery = useQuery({
    queryKey: portalQueryKeys.inbox(pageToken),
    queryFn: () =>
      notificationClient.listInboxItems({
        readState: ReadStateFilter.UNSPECIFIED,
        pageSize: 25,
        pageToken,
      }),
  });

  const preferencesQuery = useQuery({
    queryKey: portalQueryKeys.notificationPreferences,
    queryFn: () => notificationClient.getPreferences({}),
    enabled: tab === 'preferences',
  });

  const markReadMutation = useMutation({
    mutationFn: (itemId: string) => notificationClient.markInboxItemRead({ itemId }),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.inboxRoot });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.unreadCount });
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const markAllReadMutation = useMutation({
    mutationFn: () => notificationClient.markAllInboxRead({}),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.inboxRoot });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.unreadCount });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const deleteItemMutation = useMutation({
    mutationFn: (itemId: string) => notificationClient.deleteInboxItem({ itemId }),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.inboxRoot });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.unreadCount });
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const updatePrefMutation = useMutation({
    mutationFn: ({
      category,
      channel,
      enabled,
    }: {
      readonly category: string;
      readonly channel: string;
      readonly enabled: boolean;
    }) =>
      notificationClient.updatePreferences({
        patches: [
          {
            category,
            channel,
            action: { case: 'enabled', value: enabled },
          },
        ],
      }),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.notificationPreferences });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const resetPrefsMutation = useMutation({
    mutationFn: () => notificationClient.resetPreferences({}),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.notificationPreferences });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const items = inboxQuery.data?.items ?? [];
  const nextPageToken = inboxQuery.data?.nextPageToken ?? '';
  const prevPageToken = inboxQuery.data?.prevPageToken ?? '';
  const preferences = preferencesQuery.data?.preferences ?? [];
  const hasUnread = items.some((item) => !item.readAt);

  return (
    <div className="flex flex-col gap-5">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <SegmentedTabs<NotificationTab>
          value={tab}
          onValueChange={setTab}
          items={[
            { value: 'inbox', label: m.notifications.inboxTab },
            { value: 'preferences', label: m.notifications.preferencesTab },
          ]}
        />
        {tab === 'inbox' && hasUnread && (
          <Button
            variant="secondary"
            size="xs"
            loading={markAllReadMutation.isPending}
            onClick={() => markAllReadMutation.mutate()}
          >
            <CheckCheck size={14} />
            {m.notifications.markAllRead}
          </Button>
        )}
        {tab === 'preferences' && preferences.length > 0 && (
          <SectionAction disabled={resetPrefsMutation.isPending} onClick={() => resetPrefsMutation.mutate()}>
            <RotateCcw size={13} />
            {m.notifications.resetPreferences}
          </SectionAction>
        )}
      </div>

      {tab === 'inbox' ? (
        <SettingsSection
          footer={
            nextPageToken || prevPageToken ? (
              <CursorPagination
                prevPageToken={prevPageToken}
                nextPageToken={nextPageToken}
                loading={inboxQuery.isFetching}
                prevLabel={m.common.prev}
                nextLabel={m.common.next}
                onNavigate={setPageToken}
              />
            ) : undefined
          }
        >
          {inboxQuery.isPending ? (
            <SettingsRow>
              <Spinner />
            </SettingsRow>
          ) : items.length === 0 ? (
            <EmptyState icon={<Bell size={18} />} title={m.notifications.emptyInbox} />
          ) : (
            items.map((item) => {
              const unread = !item.readAt;
              return (
                <SettingsRow
                  key={item.id}
                  align="start"
                  stack="sm"
                  label={
                    <span className="inline-flex flex-wrap items-center gap-2">
                      {unread && <span className="size-2 shrink-0 rounded-full bg-accent" aria-hidden="true" />}
                      <span className={unread ? 'font-medium text-ink' : 'text-ink-2'}>{item.title}</span>
                      <Badge tone={severityTone(item.severity)}>{item.category}</Badge>
                    </span>
                  }
                  description={
                    <span className="flex flex-col gap-1">
                      {item.body && <span>{item.body}</span>}
                      <span className="text-[11.5px] text-ink-3">{formatDateTime(item.createdAt, locale)}</span>
                    </span>
                  }
                >
                  <div className="flex items-center gap-1.5">
                    {unread && (
                      <Button
                        variant="ghost"
                        size="xs"
                        disabled={markReadMutation.isPending}
                        onClick={() => markReadMutation.mutate(item.id)}
                      >
                        {m.notifications.markRead}
                      </Button>
                    )}
                    <Button
                      variant="dangerGhost"
                      size="xs"
                      disabled={deleteItemMutation.isPending}
                      onClick={() => deleteItemMutation.mutate(item.id)}
                    >
                      <Trash2 size={13} />
                    </Button>
                  </div>
                </SettingsRow>
              );
            })
          )}
        </SettingsSection>
      ) : (
        <div className="flex flex-col gap-4">
          {preferencesQuery.isPending ? (
            <SettingsSection>
              <SettingsRow>
                <Spinner />
              </SettingsRow>
            </SettingsSection>
          ) : preferences.length === 0 ? (
            <SettingsSection>
              <SettingsRow>
                <span className="text-[13px] text-ink-3">{m.common.empty}</span>
              </SettingsRow>
            </SettingsSection>
          ) : (
            preferences.map((cat) => {
              const required = cat.optOutPolicy === OptOutPolicy.REQUIRED;
              return (
                <SettingsSection
                  key={cat.category}
                  title={cat.category}
                  action={required ? <Badge tone="neutral">{m.notifications.requiredPolicy}</Badge> : undefined}
                >
                  {cat.channels.map((ch) => (
                    <SettingsRow key={`${cat.category}:${ch.channel}`} label={ch.channel}>
                      <Switch
                        checked={ch.enabled}
                        disabled={required || updatePrefMutation.isPending}
                        onCheckedChange={(enabled) =>
                          updatePrefMutation.mutate({
                            category: cat.category,
                            channel: ch.channel,
                            enabled,
                          })
                        }
                      />
                    </SettingsRow>
                  ))}
                </SettingsSection>
              );
            })
          )}
        </div>
      )}
    </div>
  );
}
