import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Plus } from 'lucide-react';
import { useState, type FormEvent } from 'react';
import { toast } from 'sonner';
import { credentialClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useI18n } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import {
  Badge,
  Button,
  CalloutBanner,
  CopyButton,
  CursorPagination,
  Dialog,
  Input,
  SectionAction,
  Select,
  SettingsRow,
  SettingsSection,
  Spinner,
} from '#shared/ui';

export function PersonalTokensCard() {
  const { m, locale } = useI18n();
  const queryClient = useQueryClient();

  const [pageToken, setPageToken] = useState('');
  const [patDialogOpen, setPatDialogOpen] = useState(false);
  const [patName, setPatName] = useState('');
  const [patEnv, setPatEnv] = useState('live');
  const [revealedSecret, setRevealedSecret] = useState<string | null>(null);

  const patsQuery = useQuery({
    queryKey: portalQueryKeys.pats(pageToken),
    queryFn: () => credentialClient.listPersonalAccessTokens({ pageSize: 20, pageToken }),
  });

  const createPatMutation = useMutation({
    mutationFn: () =>
      credentialClient.createPersonalAccessToken({
        name: patName.trim(),
        scopes: ['iam:self:read', 'iam:team:read'],
        environment: patEnv,
      }),
    onSuccess(resp) {
      setRevealedSecret(resp.rawToken);
      setPatName('');
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.patsRoot });
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const rotatePatMutation = useMutation({
    mutationFn: (tokenId: string) => credentialClient.rotatePersonalAccessToken({ tokenId }),
    onSuccess(resp) {
      setRevealedSecret(resp.rawToken);
      setPatDialogOpen(true);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.patsRoot });
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const revokePatMutation = useMutation({
    mutationFn: (tokenId: string) => credentialClient.revokePersonalAccessToken({ tokenId }),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.patsRoot });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const pats = patsQuery.data?.items ?? [];
  const nextPageToken = patsQuery.data?.nextPageToken ?? '';
  const prevPageToken = patsQuery.data?.prevPageToken ?? '';

  function handleCreateSubmit(event: FormEvent) {
    event.preventDefault();
    if (!patName.trim()) return;
    createPatMutation.mutate();
  }

  return (
    <>
      <SettingsSection
        title={m.account.patsSection}
        action={
          <SectionAction
            onClick={() => {
              setRevealedSecret(null);
              setPatName('');
              setPatDialogOpen(true);
            }}
          >
            <Plus size={13} />
            {m.account.createPat}
          </SectionAction>
        }
        footer={
          nextPageToken || prevPageToken ? (
            <CursorPagination
              prevPageToken={prevPageToken}
              nextPageToken={nextPageToken}
              loading={patsQuery.isFetching}
              prevLabel={m.common.prev}
              nextLabel={m.common.next}
              onNavigate={setPageToken}
            />
          ) : undefined
        }
      >
        {patsQuery.isPending ? (
          <SettingsRow>
            <Spinner />
          </SettingsRow>
        ) : pats.length === 0 ? (
          <SettingsRow>
            <span className="text-[13px] text-ink-3">{m.common.empty}</span>
          </SettingsRow>
        ) : (
          pats.map((pat) => {
            const isRevoked = Boolean(pat.revokedAt);
            return (
              <SettingsRow
                key={pat.id}
                label={
                  <span className="inline-flex items-center gap-2">
                    <span>{pat.name}</span>
                    <Badge tone={isRevoked ? 'neutral' : 'ok'}>{isRevoked ? m.common.revoked : m.common.active}</Badge>
                  </span>
                }
                description={`${pat.tokenPrefix}… · ${pat.environment} · ${formatDateTime(pat.createdAt, locale)}`}
              >
                {!isRevoked && (
                  <div className="flex items-center gap-1.5">
                    <Button
                      variant="ghost"
                      size="xs"
                      disabled={rotatePatMutation.isPending}
                      onClick={() => rotatePatMutation.mutate(pat.id)}
                    >
                      {m.account.rotate}
                    </Button>
                    <Button
                      variant="dangerGhost"
                      size="xs"
                      disabled={revokePatMutation.isPending}
                      onClick={() => revokePatMutation.mutate(pat.id)}
                    >
                      {m.account.revoke}
                    </Button>
                  </div>
                )}
              </SettingsRow>
            );
          })
        )}
      </SettingsSection>

      <Dialog
        open={patDialogOpen}
        onOpenChange={setPatDialogOpen}
        title={m.account.createPat}
        closeLabel={m.common.close}
      >
        {revealedSecret ? (
          <div className="flex flex-col gap-3">
            <CalloutBanner tone="warning">{m.account.secretOnceNotice}</CalloutBanner>
            <div className="flex items-center gap-2 rounded-[var(--radius-control)] border border-line bg-inset px-3 py-2 font-mono text-[12.5px]">
              <span className="min-w-0 flex-1 break-all">{revealedSecret}</span>
              <CopyButton value={revealedSecret} copyLabel={m.common.copy} copiedLabel={m.common.copied} />
            </div>
            <div className="flex justify-end">
              <Button variant="primary" size="sm" onClick={() => setPatDialogOpen(false)}>
                {m.common.close}
              </Button>
            </div>
          </div>
        ) : (
          <form className="flex flex-col gap-3" onSubmit={handleCreateSubmit}>
            <Input
              value={patName}
              onChange={(event) => setPatName(event.target.value)}
              placeholder={m.account.patNamePlaceholder}
              required
            />
            <Select
              value={patEnv}
              onChange={(event) => setPatEnv(event.target.value)}
              aria-label={m.account.patEnvLabel}
              options={[
                { value: 'live', label: 'live' },
                { value: 'test', label: 'test' },
              ]}
            />
            <div className="flex justify-end gap-2 pt-1">
              <Button variant="secondary" size="sm" onClick={() => setPatDialogOpen(false)}>
                {m.common.cancel}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={createPatMutation.isPending}
                disabled={!patName.trim()}
              >
                {m.common.create}
              </Button>
            </div>
          </form>
        )}
      </Dialog>
    </>
  );
}
