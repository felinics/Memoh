import {
  AlertDialog,
  Badge,
  Button,
  CursorPagination,
  SectionAction,
  SettingsRow,
  SettingsSection,
  Skeleton,
} from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Laptop } from 'lucide-react';
import { useState } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useLocale, useMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';

export function SessionsCard() {
  const m = useMessages();
  const { locale } = useLocale();
  const queryClient = useQueryClient();
  const [pageToken, setPageToken] = useState('');
  const [revokeTargetId, setRevokeTargetId] = useState<string | null>(null);
  const [revokeOthersOpen, setRevokeOthersOpen] = useState(false);

  const sessionsQuery = useQuery({
    queryKey: portalQueryKeys.sessions(pageToken),
    queryFn: () => accountClient.listSessions({ pageSize: 20, pageToken }),
  });

  const revokeSessionMutation = useMutation({
    mutationFn: (sessionId: string) => accountClient.revokeSession({ sessionId }),
    onSuccess() {
      setRevokeTargetId(null);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.sessionsRoot });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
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
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  const sessions = sessionsQuery.data?.items ?? [];
  const nextPageToken = sessionsQuery.data?.nextPageToken ?? '';
  const prevPageToken = sessionsQuery.data?.prevPageToken ?? '';

  return (
    <>
      <SettingsSection
        title={m.account_sessionsSection()}
        action={
          sessions.length > 1 ? (
            <SectionAction disabled={revokeOtherSessionsMutation.isPending} onClick={() => setRevokeOthersOpen(true)}>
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
        ) : sessions.length === 0 ? (
          <SettingsRow>
            <span className="text-[13px] text-ink-3">{m.common_empty()}</span>
          </SettingsRow>
        ) : (
          sessions.map((session) => (
            <SettingsRow
              key={session.id}
              leading={<Laptop size={15} className="text-ink-2" />}
              label={
                <span className="inline-flex items-center gap-2">
                  <span>{session.userAgentSummary || session.id.slice(0, 8)}</span>
                  {session.isCurrent && <Badge tone="accent">{m.common_current()}</Badge>}
                </span>
              }
              description={`${session.ipMasked || '—'} · ${formatDateTime(session.lastSeenAt ?? session.createdAt, locale)}`}
            >
              {!session.isCurrent && (
                <Button
                  variant="dangerGhost"
                  size="xs"
                  disabled={revokeSessionMutation.isPending}
                  onClick={() => setRevokeTargetId(session.id)}
                >
                  {m.account_revoke()}
                </Button>
              )}
            </SettingsRow>
          ))
        )}
      </SettingsSection>

      <AlertDialog
        open={revokeTargetId !== null}
        onOpenChange={(next) => {
          if (!next) setRevokeTargetId(null);
        }}
        title={m.account_revokeSessionConfirmTitle()}
        description={m.account_revokeSessionConfirmDesc()}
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
        onOpenChange={setRevokeOthersOpen}
        title={m.account_revokeOthersConfirmTitle()}
        description={m.account_revokeOthersConfirmDesc()}
        confirmLabel={m.account_revokeOthers()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={revokeOtherSessionsMutation.isPending}
        onConfirm={() => revokeOtherSessionsMutation.mutate()}
      />
    </>
  );
}
