import { isInvalidPageTokenError } from '@memoh/api-sdk';
import {
  AlertDialog,
  Badge,
  Button,
  CursorPagination,
  SectionAction,
  SettingsRow,
  SettingsSection,
  Skeleton,
  cn,
} from '@memoh/ui';
import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Globe, Laptop, Smartphone, Tablet, Trash2 } from 'lucide-react';
import { useState } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useLocale, useMessages } from '#shared/i18n';
import { parseDeviceAgent, type DeviceKind } from '#shared/lib/deviceAgent';
import { formatDateTime } from '#shared/lib/format';
import { InlineRefreshErrorBanner } from '#shared/ui/InlineRefreshErrorBanner';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

function SessionDeviceIcon({ kind }: { readonly kind: DeviceKind }) {
  switch (kind) {
    case 'mobile':
      return <Smartphone size={15} className="text-ink-2" aria-hidden="true" data-device-kind="mobile" />;
    case 'tablet':
      return <Tablet size={15} className="text-ink-2" aria-hidden="true" data-device-kind="tablet" />;
    case 'desktop':
      return <Laptop size={15} className="text-ink-2" aria-hidden="true" data-device-kind="desktop" />;
    default:
      return <Globe size={15} className="text-ink-2" aria-hidden="true" data-device-kind="unknown" />;
  }
}

export function SessionsCard() {
  const m = useMessages();
  const { locale } = useLocale();
  const { formatError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const [pageToken, setPageToken] = useState('');
  const [revokeTargetId, setRevokeTargetId] = useState<string | null>(null);
  const [revokeOthersOpen, setRevokeOthersOpen] = useState(false);

  const sessionsQuery = useQuery({
    queryKey: portalQueryKeys.sessions(pageToken),
    queryFn: () => accountClient.listSessions({ pageSize: 20, pageToken }),
    placeholderData: keepPreviousData,
  });

  const sessions = sessionsQuery.data?.items ?? [];
  const nextPageToken = sessionsQuery.data?.nextPageToken ?? '';
  const prevPageToken = sessionsQuery.data?.prevPageToken ?? '';

  const revokeSessionMutation = useMutation({
    mutationFn: (sessionId: string) => accountClient.revokeSession({ sessionId }),
    onSuccess() {
      setRevokeTargetId(null);
      // Revoking the only row of a later page empties it; return to the first page instead of a stale cursor.
      if (pageToken && sessions.length <= 1) {
        setPageToken('');
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.sessionsRoot });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  const revokeOtherSessionsMutation = useMutation({
    mutationFn: () => accountClient.revokeOtherSessions({}),
    onSuccess() {
      setRevokeOthersOpen(false);
      setPageToken('');
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.sessionsRoot });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatError(error, m.common_unknownError()));
    },
  });

  const sessionBusy = revokeSessionMutation.isPending || revokeOtherSessionsMutation.isPending;
  const canRevokeOthers =
    sessions.length > 1 || Boolean(nextPageToken || prevPageToken) || sessions.some((session) => !session.isCurrent);

  return (
    <>
      <SettingsSection
        title={m.account_sessionsSection()}
        action={
          canRevokeOthers ? (
            <SectionAction data-sentry-unmask="" disabled={sessionBusy} onClick={() => setRevokeOthersOpen(true)}>
              <Trash2 size={12} strokeWidth={1.65} aria-hidden="true" />
              {m.account_revokeOthers()}
            </SectionAction>
          ) : undefined
        }
        footer={
          nextPageToken || prevPageToken ? (
            <CursorPagination
              prevPageToken={prevPageToken}
              nextPageToken={nextPageToken}
              loading={sessionsQuery.isFetching}
              prevLabel={m.common_prev()}
              nextLabel={m.common_next()}
              onNavigate={setPageToken}
            />
          ) : undefined
        }
      >
        {sessionsQuery.isPending ? (
          <>
            {[0, 1].map((idx) => (
              <SettingsRow key={idx}>
                <div className="flex w-full items-center justify-between py-1">
                  <div className="space-y-1.5">
                    <Skeleton className="h-4 w-44" />
                    <Skeleton className="h-3 w-32" />
                  </div>
                  <Skeleton className="h-6 w-16" />
                </div>
              </SettingsRow>
            ))}
          </>
        ) : sessionsQuery.isError && (!sessionsQuery.data || isInvalidPageTokenError(sessionsQuery.error)) ? (
          <QueryErrorState
            compact
            error={sessionsQuery.error}
            onRetry={() => void sessionsQuery.refetch()}
            retrying={sessionsQuery.isFetching}
            onResetPage={() => setPageToken('')}
          />
        ) : (
          <>
            {sessionsQuery.isError && (
              <div className="p-3">
                <InlineRefreshErrorBanner
                  error={sessionsQuery.error}
                  onRetry={() => void sessionsQuery.refetch()}
                  retrying={sessionsQuery.isFetching}
                />
              </div>
            )}
            {sessions.length === 0 ? (
              <SettingsRow>
                <span data-sentry-unmask="" className="text-[13px] text-ink-3">
                  {m.account_noSessions()}
                </span>
              </SettingsRow>
            ) : (
              <div
                aria-busy={sessionsQuery.isFetching || undefined}
                className={cn('transition-opacity', sessionsQuery.isPlaceholderData && 'opacity-60')}
              >
                {sessions.map((session) => {
                  const device = parseDeviceAgent(session.userAgentSummary, session.id);
                  const subtitleParts: string[] = [];
                  const ip = session.ipMasked.trim();
                  if (ip) subtitleParts.push(ip);
                  const activeTimestamp = session.lastSeenAt ?? session.createdAt;
                  const formattedTime = activeTimestamp ? formatDateTime(activeTimestamp, locale) : '';
                  if (formattedTime && formattedTime !== '—') {
                    subtitleParts.push(formattedTime);
                  }

                  return (
                    <SettingsRow
                      key={session.id}
                      leading={<SessionDeviceIcon kind={device.deviceKind} />}
                      label={
                        <span className="block truncate" title={session.userAgentSummary || session.id || undefined}>
                          {device.label}
                        </span>
                      }
                      description={subtitleParts.join(', ') || undefined}
                    >
                      {session.isCurrent ? (
                        <Badge tone="accent" data-sentry-unmask="">
                          {m.common_current()}
                        </Badge>
                      ) : (
                        <Button
                          variant="dangerGhost"
                          size="sm"
                          data-sentry-unmask=""
                          disabled={sessionBusy}
                          onClick={() => setRevokeTargetId(session.id)}
                        >
                          {m.account_revoke()}
                        </Button>
                      )}
                    </SettingsRow>
                  );
                })}
              </div>
            )}
          </>
        )}
      </SettingsSection>

      <AlertDialog
        open={revokeTargetId !== null}
        onOpenChange={(next) => {
          if (!next && !revokeSessionMutation.isPending) setRevokeTargetId(null);
        }}
        title={<span data-sentry-unmask="">{m.account_revokeSessionConfirmTitle()}</span>}
        description={<span data-sentry-unmask="">{m.account_revokeSessionConfirmDesc()}</span>}
        confirmLabel={m.account_revoke()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={revokeSessionMutation.isPending}
        onConfirm={() => {
          if (revokeTargetId) {
            revokeSessionMutation.mutate(revokeTargetId);
          }
        }}
      />

      <AlertDialog
        open={revokeOthersOpen}
        onOpenChange={(next) => {
          if (!revokeOtherSessionsMutation.isPending) setRevokeOthersOpen(next);
        }}
        title={<span data-sentry-unmask="">{m.account_revokeOthersConfirmTitle()}</span>}
        description={<span data-sentry-unmask="">{m.account_revokeOthersConfirmDesc()}</span>}
        confirmLabel={m.account_revokeOthers()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={revokeOtherSessionsMutation.isPending}
        onConfirm={() => revokeOtherSessionsMutation.mutate()}
      />
    </>
  );
}
