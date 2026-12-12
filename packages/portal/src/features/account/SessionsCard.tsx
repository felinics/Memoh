import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Laptop } from 'lucide-react';
import { useState } from 'react';
import { toast } from 'sonner';
import { accountClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useI18n } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { Badge, Button, CursorPagination, SectionAction, SettingsRow, SettingsSection, Spinner } from '#shared/ui';

export function SessionsCard() {
  const { m, locale } = useI18n();
  const queryClient = useQueryClient();
  const [pageToken, setPageToken] = useState('');

  const sessionsQuery = useQuery({
    queryKey: portalQueryKeys.sessions(pageToken),
    queryFn: () => accountClient.listSessions({ pageSize: 20, pageToken }),
  });

  const revokeSessionMutation = useMutation({
    mutationFn: (sessionId: string) => accountClient.revokeSession({ sessionId }),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.sessionsRoot });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const revokeOtherSessionsMutation = useMutation({
    mutationFn: () => accountClient.revokeOtherSessions({}),
    onSuccess() {
      setPageToken('');
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.sessionsRoot });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const sessions = sessionsQuery.data?.items ?? [];
  const nextPageToken = sessionsQuery.data?.nextPageToken ?? '';
  const prevPageToken = sessionsQuery.data?.prevPageToken ?? '';

  return (
    <SettingsSection
      title={m.account.sessionsSection}
      action={
        sessions.length > 1 ? (
          <SectionAction
            disabled={revokeOtherSessionsMutation.isPending}
            onClick={() => revokeOtherSessionsMutation.mutate()}
          >
            {m.account.revokeOthers}
          </SectionAction>
        ) : undefined
      }
      footer={
        nextPageToken || prevPageToken ? (
          <CursorPagination
            prevPageToken={prevPageToken}
            nextPageToken={nextPageToken}
            loading={sessionsQuery.isFetching}
            prevLabel={m.common.prev}
            nextLabel={m.common.next}
            onNavigate={setPageToken}
          />
        ) : undefined
      }
    >
      {sessionsQuery.isPending ? (
        <SettingsRow>
          <Spinner />
        </SettingsRow>
      ) : sessions.length === 0 ? (
        <SettingsRow>
          <span className="text-[13px] text-ink-3">{m.common.empty}</span>
        </SettingsRow>
      ) : (
        sessions.map((session) => (
          <SettingsRow
            key={session.id}
            leading={<Laptop size={15} className="text-ink-2" />}
            label={
              <span className="inline-flex items-center gap-2">
                <span>{session.userAgentSummary || session.id.slice(0, 8)}</span>
                {session.isCurrent && <Badge tone="accent">{m.common.current}</Badge>}
              </span>
            }
            description={`${session.ipMasked || '—'} · ${formatDateTime(session.lastSeenAt ?? session.createdAt, locale)}`}
          >
            {!session.isCurrent && (
              <Button
                variant="dangerGhost"
                size="xs"
                disabled={revokeSessionMutation.isPending}
                onClick={() => revokeSessionMutation.mutate(session.id)}
              >
                {m.account.revoke}
              </Button>
            )}
          </SettingsRow>
        ))
      )}
    </SettingsSection>
  );
}
