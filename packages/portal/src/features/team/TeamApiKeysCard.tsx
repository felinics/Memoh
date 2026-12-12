import { zodResolver } from '@hookform/resolvers/zod';
import {
  Badge,
  Button,
  CalloutBanner,
  CopyButton,
  CursorPagination,
  Dialog,
  FieldStack,
  Input,
  SecretInput,
  SectionAction,
  Select,
  SettingsRow,
  SettingsSection,
} from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Key, Plus } from 'lucide-react';
import { useId, useState } from 'react';
import { useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { credentialClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useLocale, useMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { useActiveTeamId } from '#shared/session/teamStore';

const createTeamApiKeySchema = z.object({
  name: z.string().trim().min(1).max(120),
  environment: z.enum(['live', 'test']),
});

type CreateTeamApiKeyFormValues = z.infer<typeof createTeamApiKeySchema>;

export function TeamApiKeysCard({ canManageTeam }: { readonly canManageTeam: boolean }) {
  const m = useMessages();
  const { locale } = useLocale();
  const queryClient = useQueryClient();
  const activeTeamId = useActiveTeamId();
  const apiKeyNameId = useId();
  const apiKeyEnvId = useId();

  const [cursorState, setCursorState] = useState<{ readonly teamId: string | null; readonly token: string }>({
    teamId: activeTeamId,
    token: '',
  });
  const pageToken = cursorState.teamId === activeTeamId ? cursorState.token : '';
  const setPageToken = (token: string) => setCursorState({ teamId: activeTeamId, token });
  const [apiKeyOpen, setApiKeyOpen] = useState(false);
  const [revealedKey, setRevealedKey] = useState<string | null>(null);

  const {
    control,
    register,
    handleSubmit,
    reset,
    formState: { errors },
  } = useForm<CreateTeamApiKeyFormValues>({
    resolver: zodResolver(createTeamApiKeySchema),
    defaultValues: { name: '', environment: 'live' },
  });

  const watchedApiKeyName = useWatch({ control, name: 'name' }) ?? '';

  const apiKeysQuery = useQuery({
    queryKey: portalQueryKeys.teamApiKeys(activeTeamId, pageToken),
    queryFn: () => credentialClient.listTeamAPIKeys({ pageSize: 20, pageToken }),
    enabled: Boolean(activeTeamId),
  });

  const createApiKeyMutation = useMutation({
    mutationFn: (values: CreateTeamApiKeyFormValues) =>
      credentialClient.createTeamAPIKey({
        name: values.name,
        scopes: ['iam:team:read'],
        environment: values.environment,
      }),
    onSuccess(resp) {
      setRevealedKey(resp.rawKey);
      reset({ name: '', environment: 'live' });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.teamApiKeysRoot(activeTeamId) });
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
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
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  const revokeApiKeyMutation = useMutation({
    mutationFn: (keyId: string) => credentialClient.revokeTeamAPIKey({ keyId }),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.teamApiKeysRoot(activeTeamId) });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  const apiKeys = apiKeysQuery.data?.items ?? [];
  const nextPageToken = apiKeysQuery.data?.nextPageToken ?? '';
  const prevPageToken = apiKeysQuery.data?.prevPageToken ?? '';

  return (
    <>
      <SettingsSection
        title={m.team_apiKeysSection()}
        action={
          canManageTeam ? (
            <SectionAction
              onClick={() => {
                setRevealedKey(null);
                reset({ name: '', environment: 'live' });
                setApiKeyOpen(true);
              }}
            >
              <Plus size={13} />
              {m.team_createApiKey()}
            </SectionAction>
          ) : undefined
        }
        footer={
          nextPageToken || prevPageToken ? (
            <CursorPagination
              prevPageToken={prevPageToken}
              nextPageToken={nextPageToken}
              loading={apiKeysQuery.isFetching}
              prevLabel={m.common_prev()}
              nextLabel={m.common_next()}
              onNavigate={setPageToken}
            />
          ) : undefined
        }
      >
        {apiKeys.length === 0 ? (
          <SettingsRow>
            <span className="text-[13px] text-ink-3">{m.common_empty()}</span>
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
                    <Badge tone={isRevoked ? 'neutral' : 'ok'}>
                      {isRevoked ? m.common_revoked() : m.common_active()}
                    </Badge>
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
                      {m.account_rotate()}
                    </Button>
                    <Button
                      variant="dangerGhost"
                      size="xs"
                      disabled={revokeApiKeyMutation.isPending}
                      onClick={() => revokeApiKeyMutation.mutate(key.id)}
                    >
                      {m.team_revoke()}
                    </Button>
                  </div>
                )}
              </SettingsRow>
            );
          })
        )}
      </SettingsSection>

      <Dialog
        open={apiKeyOpen}
        onOpenChange={setApiKeyOpen}
        title={m.team_createApiKey()}
        closeLabel={m.common_close()}
      >
        {revealedKey ? (
          <div className="flex flex-col gap-3">
            <CalloutBanner tone="warning">{m.account_secretOnceNotice()}</CalloutBanner>
            <div className="flex items-center gap-2">
              <SecretInput
                readOnly
                value={revealedKey}
                aria-label={m.team_apiKeysSection()}
                className="flex-1"
                inputClassName="font-mono text-[12.5px]"
              />
              <CopyButton value={revealedKey} copyLabel={m.common_copy()} copiedLabel={m.common_copied()} />
            </div>
            <div className="flex justify-end">
              <Button variant="primary" size="sm" onClick={() => setApiKeyOpen(false)}>
                {m.common_close()}
              </Button>
            </div>
          </div>
        ) : (
          <form
            className="flex flex-col gap-3.5"
            noValidate
            onSubmit={(event) => void handleSubmit((values) => createApiKeyMutation.mutate(values))(event)}
          >
            <FieldStack label={m.team_createApiKey()} htmlFor={apiKeyNameId} error={errors.name?.message} required>
              <Input
                id={apiKeyNameId}
                placeholder={m.team_apiKeyNamePlaceholder()}
                aria-invalid={Boolean(errors.name)}
                {...register('name')}
              />
            </FieldStack>
            <FieldStack label={m.account_patEnvLabel()} htmlFor={apiKeyEnvId} error={errors.environment?.message}>
              <Select
                id={apiKeyEnvId}
                aria-invalid={Boolean(errors.environment)}
                options={[
                  { value: 'live', label: 'live' },
                  { value: 'test', label: 'test' },
                ]}
                {...register('environment')}
              />
            </FieldStack>
            <div className="flex justify-end gap-2 pt-1">
              <Button variant="secondary" size="sm" onClick={() => setApiKeyOpen(false)}>
                {m.common_cancel()}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={createApiKeyMutation.isPending}
                disabled={!watchedApiKeyName.trim()}
              >
                {m.common_create()}
              </Button>
            </div>
          </form>
        )}
      </Dialog>
    </>
  );
}
