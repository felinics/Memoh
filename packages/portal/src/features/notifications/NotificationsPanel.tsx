import { OptOutPolicy, ReadStateFilter, Severity, isInvalidPageTokenError } from '@memoh/api-sdk';
import {
  Badge,
  Button,
  CursorPagination,
  EmptyState,
  SectionAction,
  SegmentedTabs,
  SettingsRow,
  SettingsSection,
  Skeleton,
  Spinner,
  Switch,
  cn,
} from '@memoh/ui';
import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { ArrowUpRight, Bell, CheckCheck, RotateCcw, Trash2 } from 'lucide-react';
import { useCallback, useState } from 'react';
import { toast } from 'sonner';
import { notificationClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { useNotificationLabels } from '#shared/api/notificationContext';
import type { NotificationCategoryLabelResolver, NotificationChannelLabelResolver } from '#shared/api/notifications';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { DeepLinkAnchor } from '#shared/deeplink/DeepLinkAnchor';
import {
  inferNotificationsTabFromSearch,
  parseNotificationsSearch,
  searchStrToRecord,
  type OssNotificationsFilter,
  type OssNotificationsTab,
} from '#shared/deeplink/catalog';
import { buildHrefWithUpdatedSearch, useOptionalPortalLocation } from '#shared/deeplink/routerLocation';
import { sanitizeActionPath } from '#shared/deeplink/safeReturnTo';
import { useLocale, useMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

interface PendingInboxAction {
  readonly id: string;
  readonly kind: 'read' | 'delete';
}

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

function NotificationRowsSkeleton() {
  return (
    <>
      {[0, 1, 2].map((idx) => (
        <SettingsRow key={idx} align="start">
          <div className="flex w-full flex-col gap-2 py-1">
            <div className="flex items-center gap-2">
              <Skeleton className="h-4 w-44" />
              <Skeleton className="h-4 w-16 rounded-full" />
            </div>
            <Skeleton className="h-3.5 w-3/4" />
            <Skeleton className="h-3 w-28" />
          </div>
        </SettingsRow>
      ))}
    </>
  );
}

export interface NotificationsPanelProps {
  /** Optional local category label resolver merged ahead of PortalProviders and built-in OSS labels. */
  readonly resolveCategory?: NotificationCategoryLabelResolver;
  /** Optional local channel label resolver merged ahead of PortalProviders and built-in labels. */
  readonly resolveChannel?: NotificationChannelLabelResolver;
}

export function NotificationsPanel({ resolveCategory, resolveChannel }: NotificationsPanelProps = {}) {
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError } = usePortalErrorFormatter();
  const { formatCategory, formatChannel } = useNotificationLabels({ resolveCategory, resolveChannel });
  const queryClient = useQueryClient();
  const location = useOptionalPortalLocation();

  const [localTab, setLocalTab] = useState<OssNotificationsTab>('inbox');
  const [localFilter, setLocalFilter] = useState<OssNotificationsFilter>('all');
  const [pageToken, setPageToken] = useState('');
  const [pendingInboxAction, setPendingInboxAction] = useState<PendingInboxAction | null>(null);
  const [pendingPrefKey, setPendingPrefKey] = useState<string | null>(null);

  const parsedSearch = location.hasRouter ? parseNotificationsSearch(searchStrToRecord(location.searchStr)) : {};
  const tab: OssNotificationsTab = location.hasRouter ? inferNotificationsTabFromSearch(parsedSearch) : localTab;
  const filter: OssNotificationsFilter = location.hasRouter ? (parsedSearch.filter ?? 'all') : localFilter;

  const handleTabChange = useCallback(
    (nextTab: OssNotificationsTab) => {
      if (!location.hasRouter) {
        setLocalTab(nextTab);
        return;
      }
      const nextHref = buildHrefWithUpdatedSearch(location.href, {
        tab: nextTab === 'inbox' ? null : nextTab,
        filter: nextTab === 'inbox' ? (filter === 'all' ? null : filter) : null,
      });
      location.navigateHref(nextHref, { replace: true });
    },
    [filter, location],
  );

  const handleFilterChange = useCallback(
    (nextFilter: OssNotificationsFilter) => {
      setPageToken('');
      if (!location.hasRouter) {
        setLocalFilter(nextFilter);
        return;
      }
      const nextHref = buildHrefWithUpdatedSearch(location.href, {
        filter: nextFilter === 'all' ? null : nextFilter,
      });
      location.navigateHref(nextHref, { replace: true });
    },
    [location],
  );

  const readState = filter === 'unread' ? ReadStateFilter.UNREAD : ReadStateFilter.UNSPECIFIED;

  const inboxQuery = useQuery({
    queryKey: [...portalQueryKeys.inbox(pageToken), filter, locale] as const,
    queryFn: () =>
      notificationClient.listInboxItems({
        readState,
        pageSize: 25,
        pageToken,
      }),
    placeholderData: keepPreviousData,
  });

  const preferencesQuery = useQuery({
    queryKey: portalQueryKeys.notificationPreferences,
    queryFn: () => notificationClient.getPreferences({}),
    enabled: tab === 'preferences',
  });

  const markReadMutation = useMutation({
    mutationFn: (itemId: string) => notificationClient.markInboxItemRead({ itemId }),
    onMutate(itemId) {
      setPendingInboxAction({ id: itemId, kind: 'read' });
    },
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.inboxRoot });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.unreadCount });
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
    onSettled() {
      setPendingInboxAction(null);
    },
  });

  const markAllReadMutation = useMutation({
    mutationFn: () => notificationClient.markAllInboxRead({}),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.inboxRoot });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.unreadCount });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  const deleteItemMutation = useMutation({
    mutationFn: (itemId: string) => notificationClient.deleteInboxItem({ itemId }),
    onMutate(itemId) {
      setPendingInboxAction({ id: itemId, kind: 'delete' });
    },
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.inboxRoot });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.unreadCount });
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
    onSettled() {
      setPendingInboxAction(null);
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
    onMutate({ category, channel }) {
      setPendingPrefKey(`${category}:${channel}`);
    },
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.notificationPreferences });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
    onSettled() {
      setPendingPrefKey(null);
    },
  });

  const resetPrefsMutation = useMutation({
    mutationFn: () => notificationClient.resetPreferences({}),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.notificationPreferences });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  function handleOpenAction(itemId: string, unread: boolean, actionPath: string) {
    if (unread) {
      markReadMutation.mutate(itemId);
    }
    const parsed = new URL(actionPath, 'http://memoh.local');
    const targetHref = `${parsed.pathname}${parsed.search}${parsed.hash}`;
    location.navigateHref(targetHref);
  }

  const items = inboxQuery.data?.items ?? [];
  const nextPageToken = inboxQuery.data?.nextPageToken ?? '';
  const prevPageToken = inboxQuery.data?.prevPageToken ?? '';
  const preferences = preferencesQuery.data?.preferences ?? [];
  const hasUnread = items.some((item) => !item.readAt);
  const hasEditablePreferences = preferences.some((cat) => cat.optOutPolicy !== OptOutPolicy.REQUIRED);
  const inboxBusy = markReadMutation.isPending || deleteItemMutation.isPending || markAllReadMutation.isPending;
  const prefsBusy = updatePrefMutation.isPending || resetPrefsMutation.isPending;

  return (
    <div className="flex flex-col gap-5">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <SegmentedTabs<OssNotificationsTab>
          value={tab}
          onValueChange={handleTabChange}
          items={[
            { value: 'inbox', label: <span data-sentry-unmask="">{m.notifications_inboxTab()}</span> },
            { value: 'preferences', label: <span data-sentry-unmask="">{m.notifications_preferencesTab()}</span> },
          ]}
        />
        {tab === 'preferences' && preferences.length > 0 && (
          <SectionAction
            data-sentry-unmask=""
            loading={resetPrefsMutation.isPending}
            disabled={prefsBusy || !hasEditablePreferences}
            leadingIcon={<RotateCcw size={13} />}
            onClick={() => resetPrefsMutation.mutate()}
          >
            {m.notifications_resetPreferences()}
          </SectionAction>
        )}
      </div>

      {tab === 'inbox' ? (
        <DeepLinkAnchor id="notifications.inbox">
          <div className="flex flex-col">
            <div className="mb-1.5 flex min-h-6 flex-wrap items-center justify-between gap-2 px-3.5">
              <fieldset
                className="m-0 inline-flex items-center gap-1 border-0 p-0"
                aria-label={m.notifications_inboxTab()}
              >
                {(
                  [
                    { value: 'all', label: m.notifications_filterAll() },
                    { value: 'unread', label: m.notifications_filterUnread() },
                  ] as const
                ).map((option) => {
                  const active = filter === option.value;
                  return (
                    <button
                      key={option.value}
                      type="button"
                      aria-pressed={active}
                      data-sentry-unmask=""
                      onClick={() => handleFilterChange(option.value)}
                      className={cn(
                        'cursor-pointer rounded-full px-2.5 py-0.5 text-[12px] leading-4 font-medium transition-colors outline-none focus-visible:ring-2 focus-visible:ring-accent/40',
                        active ? 'bg-selected text-ink' : 'text-ink-3 hover:bg-hover-soft hover:text-ink',
                      )}
                    >
                      {option.label}
                    </button>
                  );
                })}
              </fieldset>
              {hasUnread && (
                <SectionAction
                  data-sentry-unmask=""
                  loading={markAllReadMutation.isPending}
                  disabled={inboxBusy}
                  leadingIcon={<CheckCheck size={13} />}
                  onClick={() => markAllReadMutation.mutate()}
                >
                  {m.notifications_markAllRead()}
                </SectionAction>
              )}
            </div>
            <SettingsSection
              footer={
                nextPageToken || prevPageToken ? (
                  <CursorPagination
                    prevPageToken={prevPageToken}
                    nextPageToken={nextPageToken}
                    loading={inboxQuery.isFetching}
                    prevLabel={m.common_prev()}
                    nextLabel={m.common_next()}
                    onNavigate={setPageToken}
                  />
                ) : undefined
              }
            >
              {inboxQuery.isPending ? (
                <NotificationRowsSkeleton />
              ) : inboxQuery.isError && (!inboxQuery.data || isInvalidPageTokenError(inboxQuery.error)) ? (
                <QueryErrorState
                  compact
                  error={inboxQuery.error}
                  onRetry={() => void inboxQuery.refetch()}
                  retrying={inboxQuery.isFetching}
                  onResetPage={() => setPageToken('')}
                />
              ) : (
                <>
                  {inboxQuery.isError && (
                    <div className="p-3">
                      <InlineRefreshErrorBanner
                        error={inboxQuery.error}
                        onRetry={() => void inboxQuery.refetch()}
                        retrying={inboxQuery.isFetching}
                      />
                    </div>
                  )}
                  {items.length === 0 ? (
                    <EmptyState
                      icon={<Bell size={18} />}
                      title={
                        <span data-sentry-unmask="">
                          {filter === 'unread' ? m.notifications_emptyUnread() : m.notifications_emptyInbox()}
                        </span>
                      }
                    />
                  ) : (
                    <div
                      aria-busy={inboxQuery.isFetching || undefined}
                      className={cn('transition-opacity', inboxQuery.isPlaceholderData && 'opacity-60')}
                    >
                      {items.map((item) => {
                        const unread = !item.readAt;
                        const safeActionPath = sanitizeActionPath(item.actionPath);
                        const markingThis =
                          markReadMutation.isPending &&
                          pendingInboxAction?.id === item.id &&
                          pendingInboxAction.kind === 'read';
                        const deletingThis =
                          deleteItemMutation.isPending &&
                          pendingInboxAction?.id === item.id &&
                          pendingInboxAction.kind === 'delete';
                        return (
                          <SettingsRow
                            key={item.id}
                            align="start"
                            stack="sm"
                            label={
                              <span className="inline-flex flex-wrap items-center gap-2">
                                {unread && (
                                  <span className="size-2 shrink-0 rounded-full bg-accent" aria-hidden="true" />
                                )}
                                {safeActionPath ? (
                                  <button
                                    type="button"
                                    onClick={() => handleOpenAction(item.id, unread, safeActionPath)}
                                    className={cn(
                                      'cursor-pointer rounded-[var(--radius-xs)] text-left outline-none hover:underline focus-visible:ring-2 focus-visible:ring-accent/40',
                                      unread ? 'font-medium text-ink' : 'text-ink-2',
                                    )}
                                  >
                                    {item.title}
                                  </button>
                                ) : (
                                  <span className={unread ? 'font-medium text-ink' : 'text-ink-2'}>{item.title}</span>
                                )}
                                <Badge tone={severityTone(item.severity)}>{formatCategory(item.category)}</Badge>
                              </span>
                            }
                            description={
                              <span className="flex flex-col gap-1">
                                {item.body && <span>{item.body}</span>}
                                <span className="text-[11.5px] text-ink-3">
                                  {formatDateTime(item.createdAt, locale)}
                                </span>
                              </span>
                            }
                          >
                            <div className="flex items-center gap-1.5">
                              {safeActionPath && (
                                <Button
                                  variant="ghost"
                                  size="sm"
                                  data-sentry-unmask=""
                                  onClick={() => handleOpenAction(item.id, unread, safeActionPath)}
                                >
                                  {m.notifications_openAction()}
                                  <ArrowUpRight size={13} aria-hidden="true" />
                                </Button>
                              )}
                              {unread && (
                                <Button
                                  variant="ghost"
                                  size="sm"
                                  data-sentry-unmask=""
                                  loading={markingThis}
                                  disabled={inboxBusy}
                                  onClick={() => markReadMutation.mutate(item.id)}
                                >
                                  {m.notifications_markRead()}
                                </Button>
                              )}
                              <Button
                                variant="dangerGhost"
                                size="sm"
                                aria-label={m.common_delete()}
                                loading={deletingThis}
                                disabled={inboxBusy}
                                onClick={() => deleteItemMutation.mutate(item.id)}
                              >
                                {!deletingThis && <Trash2 size={13} />}
                              </Button>
                            </div>
                          </SettingsRow>
                        );
                      })}
                    </div>
                  )}
                </>
              )}
            </SettingsSection>
          </div>
        </DeepLinkAnchor>
      ) : (
        <DeepLinkAnchor id="notifications.preferences">
          <div className="flex flex-col gap-4">
            {preferencesQuery.isPending ? (
              <SettingsSection>
                <SettingsRow>
                  <div className="flex w-full items-center justify-between py-1">
                    <Skeleton className="h-4 w-28" />
                    <Skeleton className="h-5 w-9 rounded-full" />
                  </div>
                </SettingsRow>
                <SettingsRow>
                  <div className="flex w-full items-center justify-between py-1">
                    <Skeleton className="h-4 w-24" />
                    <Skeleton className="h-5 w-9 rounded-full" />
                  </div>
                </SettingsRow>
              </SettingsSection>
            ) : preferencesQuery.isError && !preferencesQuery.data ? (
              <SettingsSection>
                <QueryErrorState
                  compact
                  error={preferencesQuery.error}
                  onRetry={() => void preferencesQuery.refetch()}
                  retrying={preferencesQuery.isFetching}
                />
              </SettingsSection>
            ) : (
              <>
                {preferencesQuery.isError && (
                  <InlineRefreshErrorBanner
                    error={preferencesQuery.error}
                    onRetry={() => void preferencesQuery.refetch()}
                    retrying={preferencesQuery.isFetching}
                  />
                )}
                {preferences.length === 0 ? (
                  <SettingsSection>
                    <SettingsRow>
                      <span data-sentry-unmask="" className="text-[13px] text-ink-3">
                        {m.common_empty()}
                      </span>
                    </SettingsRow>
                  </SettingsSection>
                ) : (
                  preferences.map((cat) => {
                    const required = cat.optOutPolicy === OptOutPolicy.REQUIRED;
                    return (
                      <SettingsSection
                        key={cat.category}
                        title={formatCategory(cat.category)}
                        action={
                          required ? (
                            <Badge tone="neutral" data-sentry-unmask="">
                              {m.notifications_requiredPolicy()}
                            </Badge>
                          ) : undefined
                        }
                      >
                        {cat.channels.map((ch) => {
                          const prefKey = `${cat.category}:${ch.channel}`;
                          const updatingThis = updatePrefMutation.isPending && pendingPrefKey === prefKey;
                          return (
                            <SettingsRow
                              key={prefKey}
                              label={<span data-sentry-unmask="">{formatChannel(ch.channel)}</span>}
                            >
                              <div className="flex items-center gap-2">
                                {updatingThis && <Spinner size="xs" />}
                                <Switch
                                  checked={ch.enabled}
                                  disabled={required || prefsBusy}
                                  ariaLabel={`${formatCategory(cat.category)}, ${formatChannel(ch.channel)}`}
                                  onCheckedChange={(enabled) =>
                                    updatePrefMutation.mutate({
                                      category: cat.category,
                                      channel: ch.channel,
                                      enabled,
                                    })
                                  }
                                />
                              </div>
                            </SettingsRow>
                          );
                        })}
                      </SettingsSection>
                    );
                  })
                )}
              </>
            )}
          </div>
        </DeepLinkAnchor>
      )}
    </div>
  );
}
