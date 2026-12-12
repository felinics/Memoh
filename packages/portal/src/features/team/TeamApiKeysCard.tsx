import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Key, Plus } from 'lucide-react';
import { useState } from 'react';
import { toast } from 'sonner';
import { credentialClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useI18n } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { useActiveTeamId } from '#shared/session/teamStore';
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
} from '#shared/ui';

export function TeamApiKeysCard({ canManageTeam }: { readonly canManageTeam: boolean }) {
  const { m, locale } = useI18n();
  const queryClient = useQueryClient();
  const activeTeamId = useActiveTeamId();

  const [cursorState, setCursorState] = useState<{ readonly teamId: string | null; readonly token: string }>({
    teamId: activeTeamId,
    token: '',
  });
  const pageToken = cursorState.teamId === activeTeamId ? cursorState.token : '';
  const setPageToken = (token: string) => setCursorState({ teamId: activeTeamId, token });
  const [apiKeyOpen, setApiKeyOpen] = useState(false);
  const [apiKeyName, setApiKeyName] = useState('');
  const [apiKeyEnv, setApiKeyEnv] = useState('live');
  const [revealedKey, setRevealedKey] = useState<string | null>(null);

  const apiKeysQuery = useQuery({
    queryKey: portalQueryKeys.teamApiKeys(activeTeamId, pageToken),
    queryFn: () => credentialClient.listTeamAPIKeys({ pageSize: 20, pageToken }),
    enabled: Boolean(activeTeamId),
  });

  const createApiKeyMutation = useMutation({
    mutationFn: () =>
      credentialClient.createTeamAPIKey({
        name: apiKeyName.trim(),
        scopes: ['iam:team:read'],
        environment: apiKeyEnv,
      }),
    onSuccess(resp) {
      setRevealedKey(resp.rawKey);
      setApiKeyName('');
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.teamApiKeysRoot(activeTeamId) });
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const rotateApiKeyMutation = useMutation({
    mutationFn: (keyId: string) => credentialClient.rotateTeamAPIKey({ keyId }),
    onSuccess(resp) {
      setRevealedKey(resp.rawKey);
      setApiKeyOpen(true);
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.teamApiKeysRoot(activeTeamId) });
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const revokeApiKeyMutation = useMutation({
    mutationFn: (keyId: string) => credentialClient.revokeTeamAPIKey({ keyId }),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.teamApiKeysRoot(activeTeamId) });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const apiKeys = apiKeysQuery.data?.items ?? [];
  const nextPageToken = apiKeysQuery.data?.nextPageToken ?? '';
  const prevPageToken = apiKeysQuery.data?.prevPageToken ?? '';

  return (
    <>
      <SettingsSection
        title={m.team.apiKeysSection}
        action={
          canManageTeam ? (
            <SectionAction
              onClick={() => {
                setRevealedKey(null);
                setApiKeyName('');
                setApiKeyOpen(true);
              }}
            >
              <Plus size={13} />
              {m.team.createApiKey}
            </SectionAction>
          ) : undefined
        }
        footer={
          nextPageToken || prevPageToken ? (
            <CursorPagination
              prevPageToken={prevPageToken}
              nextPageToken={nextPageToken}
              loading={apiKeysQuery.isFetching}
              prevLabel={m.common.prev}
              nextLabel={m.common.next}
              onNavigate={setPageToken}
            />
          ) : undefined
        }
      >
        {apiKeys.length === 0 ? (
          <SettingsRow>
            <span className="text-[13px] text-ink-3">{m.common.empty}</span>
          </SettingsRow>
        ) : (
          apiKeys.map((key) => {
            const isRevoked = Boolean(key.revokedAt);
            return (
              <SettingsRow
                key={key.id}
                leading={<Key size={15} className="text-ink-2" />}
                label={
                  <span className="inline-flex items-center gap-2">
                    <span>{key.name}</span>
                    <Badge tone={isRevoked ? 'neutral' : 'ok'}>{isRevoked ? m.common.revoked : m.common.active}</Badge>
                  </span>
                }
                description={`${key.keyPrefix}… · ${key.environment} · ${formatDateTime(key.createdAt, locale)}`}
              >
                {canManageTeam && !isRevoked && (
                  <div className="flex items-center gap-1.5">
                    <Button
                      variant="ghost"
                      size="xs"
                      disabled={rotateApiKeyMutation.isPending}
                      onClick={() => rotateApiKeyMutation.mutate(key.id)}
                    >
                      {m.account.rotate}
                    </Button>
                    <Button
                      variant="dangerGhost"
                      size="xs"
                      disabled={revokeApiKeyMutation.isPending}
                      onClick={() => revokeApiKeyMutation.mutate(key.id)}
                    >
                      {m.team.revoke}
                    </Button>
                  </div>
                )}
              </SettingsRow>
            );
          })
        )}
      </SettingsSection>

      <Dialog open={apiKeyOpen} onOpenChange={setApiKeyOpen} title={m.team.createApiKey} closeLabel={m.common.close}>
        {revealedKey ? (
          <div className="flex flex-col gap-3">
            <CalloutBanner tone="warning">{m.account.secretOnceNotice}</CalloutBanner>
            <div className="flex items-center gap-2 rounded-[var(--radius-control)] border border-line bg-inset px-3 py-2 font-mono text-[12.5px]">
              <span className="min-w-0 flex-1 break-all">{revealedKey}</span>
              <CopyButton value={revealedKey} copyLabel={m.common.copy} copiedLabel={m.common.copied} />
            </div>
            <div className="flex justify-end">
              <Button variant="primary" size="sm" onClick={() => setApiKeyOpen(false)}>
                {m.common.close}
              </Button>
            </div>
          </div>
        ) : (
          <form
            className="flex flex-col gap-3"
            onSubmit={(event) => {
              event.preventDefault();
              createApiKeyMutation.mutate();
            }}
          >
            <Input
              value={apiKeyName}
              onChange={(event) => setApiKeyName(event.target.value)}
              placeholder={m.team.apiKeyNamePlaceholder}
              required
            />
            <Select
              value={apiKeyEnv}
              onChange={(event) => setApiKeyEnv(event.target.value)}
              options={[
                { value: 'live', label: 'live' },
                { value: 'test', label: 'test' },
              ]}
            />
            <div className="flex justify-end gap-2 pt-1">
              <Button variant="secondary" size="sm" onClick={() => setApiKeyOpen(false)}>
                {m.common.cancel}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={createApiKeyMutation.isPending}
                disabled={!apiKeyName.trim()}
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
