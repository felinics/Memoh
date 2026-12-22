import { OptOutPolicy, ReadStateFilter, isInvalidPageTokenError } from '@memoh/api-sdk';
import {
  Badge,
  Button,
  CursorPagination,
  EmptyState,
  SectionAction,
  SegmentedTabs,
  Select,
  SettingsRow,
  SettingsSection,
  Skeleton,
  Spinner,
  Switch,
  cn,
} from '@memoh/ui';
import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { ArrowUpRight, Bell, CheckCheck, RotateCcw, Trash2 } from 'lucide-react';
import { useCallback, useId, useLayoutEffect, useRef, useState } from 'react';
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

interface ScopedPageState {
  readonly scope: string;
  readonly token: string;
}

function NotificationBody({ body }: { readonly body: string }) {
  const m = useMessages();
  const bodyId = useId();
  const bodyRef = useRef<HTMLSpanElement>(null);
  const [expandedForBody, setExpandedForBody] = useState<string | null>(null);
  const [overflowing, setOverflowing] = useState(false);
  const expanded = expandedForBody === body;

  useLayoutEffect(() => {
    const el = bodyRef.current;
    if (!el || expanded) return undefined;

    let cancelled = false;
    const measure = () => {
      if (cancelled) return;
      setOverflowing(el.scrollHeight > el.clientHeight + 1);
    };

    measure();

    const observer = typeof ResizeObserver !== 'undefined' ? new ResizeObserver(measure) : null;
    observer?.observe(el);

    const fontSet = typeof document !== 'undefined' ? document.fonts : undefined;
    if (fontSet) {
      if (fontSet.status !== 'loaded' && fontSet.ready) {
        void fontSet.ready.then(measure, () => {});
      }
      fontSet.addEventListener?.('loadingdone', measure);
    }

    return () => {
      cancelled = true;
      observer?.disconnect();
      fontSet?.removeEventListener?.('loadingdone', measure);
    };
  }, [body, expanded]);

  return (
    <span className="flex flex-col items-start gap-0.5">
      <span
        id={bodyId}
        ref={bodyRef}
        className={cn('w-full break-words whitespace-pre-wrap', !expanded && 'line-clamp-2')}
      >
        {body}
      </span>
      {(overflowing || expanded) && (
        <button
          type="button"
          aria-expanded={expanded}
          aria-controls={bodyId}
          data-sentry-unmask=""
          onClick={() => setExpandedForBody((current) => (current === body ? null : body))}
          className="inline-flex cursor-pointer items-center rounded-[var(--radius-xs)] py-0.5 text-[12px] leading-4 text-ink-3 outline-none select-none hover:text-ink focus-visible:ring-2 focus-visible:ring-accent/40 max-md:-my-1.5 max-md:py-1.5"
        >
          {expanded ? m.common_showLess() : m.common_showMore()}
        </button>
      )}
    </span>
  );
}

function NotificationRowsSkeleton() {
  return (
    <>
      {[0, 1, 2].map((idx) => (
        <SettingsRow key={idx} align="start">
          <div className="flex w-full flex-col gap-2 py-1">
            <Skeleton className="h-4 w-44" />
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
  const [pageState, setPageState] = useState<ScopedPageState>({ scope: '', token: '' });
  const [pendingInboxAction, setPendingInboxAction] = useState<PendingInboxAction | null>(null);
  const [pendingPrefKey, setPendingPrefKey] = useState<string | null>(null);

  const parsedSearch = location.hasRouter ? parseNotificationsSearch(searchStrToRecord(location.searchStr)) : {};
  const tab: OssNotificationsTab = location.hasRouter ? inferNotificationsTabFromSearch(parsedSearch) : localTab;
  const filter: OssNotificationsFilter = location.hasRouter ? (parsedSearch.filter ?? 'all') : localFilter;
  const pageScope = `${tab}|${filter}`;
  const pageToken = pageState.scope === pageScope ? pageState.token : '';

  const handleTabChange = useCallback(
    (nextTab: OssNotificationsTab) => {
      setPageState({ scope: '', token: '' });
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
      setPageState({ scope: '', token: '' });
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
    onSuccess(_data, itemId) {
      const currentItems = inboxQuery.data?.items ?? [];
      const remainingUnread = currentItems.filter((item) => item.id !== itemId && !item.readAt);
      if (filter === 'unread' && pageToken && remainingUnread.length === 0) {
        setPageState({ scope: '', token: '' });
      }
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
      setPageState({ scope: '', token: '' });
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
    onSuccess(_data, itemId) {
      const currentItems = inboxQuery.data?.items ?? [];
      const remainingItems = currentItems.filter((item) => item.id !== itemId);
      if (pageToken && remainingItems.length === 0) {
        setPageState({ scope: '', token: '' });
      }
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

  function handleResetPage() {
    if (pageToken) {
      setPageState({ scope: pageScope, token: '' });
    } else {
      void inboxQuery.refetch();
    }
  }

  const showInboxErrorState =
    inboxQuery.isError &&
    (!inboxQuery.data || inboxQuery.isPlaceholderData || isInvalidPageTokenError(inboxQuery.error));
  const items = inboxQuery.data?.items ?? [];
  const nextPageToken = inboxQuery.data?.nextPageToken ?? '';
  const prevPageToken = inboxQuery.data?.prevPageToken ?? '';
  const preferences = preferencesQuery.data?.preferences ?? [];
  const hasUnread = !showInboxErrorState && items.some((item) => !item.readAt);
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
        {tab === 'inbox' ? (
          <div className="ml-auto flex items-center gap-2">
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
            <Select<OssNotificationsFilter>
              variant="quiet"
              aria-label={m.notifications_filterReadStateLabel()}
              data-sentry-unmask=""
              value={filter}
              onValueChange={handleFilterChange}
              options={[
                { value: 'all', label: <span data-sentry-unmask="">{m.notifications_filterAll()}</span> },
                { value: 'unread', label: <span data-sentry-unmask="">{m.notifications_filterUnread()}</span> },
              ]}
            />
          </div>
        ) : (
          preferences.length > 0 && (
            <SectionAction
              data-sentry-unmask=""
              loading={resetPrefsMutation.isPending}
              disabled={prefsBusy || !hasEditablePreferences}
              leadingIcon={<RotateCcw size={13} />}
              onClick={() => resetPrefsMutation.mutate()}
            >
              {m.notifications_resetPreferences()}
            </SectionAction>
          )
        )}
      </div>

      {tab === 'inbox' ? (
        <DeepLinkAnchor id="notifications.inbox">
          <SettingsSection
            footer={
              !showInboxErrorState && (nextPageToken || prevPageToken) ? (
                <CursorPagination
                  prevPageToken={prevPageToken}
                  nextPageToken={nextPageToken}
                  loading={inboxQuery.isFetching}
                  prevLabel={m.common_prev()}
                  nextLabel={m.common_next()}
                  onNavigate={(token) => setPageState({ scope: pageScope, token })}
                />
              ) : undefined
            }
          >
            {inboxQuery.isPending ? (
              <NotificationRowsSkeleton />
            ) : showInboxErrorState ? (
              <QueryErrorState
                compact
                error={inboxQuery.error}
                onRetry={() => void inboxQuery.refetch()}
                retrying={inboxQuery.isFetching}
                onResetPage={handleResetPage}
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
                              {unread && <span className="size-2 shrink-0 rounded-full bg-accent" aria-hidden="true" />}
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
                            </span>
                          }
                          description={
                            <span className="flex flex-col gap-1">
                              {item.body && <NotificationBody body={item.body} />}
                              <span className="text-[11.5px] text-ink-3">{formatDateTime(item.createdAt, locale)}</span>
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
