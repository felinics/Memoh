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
  Skeleton,
} from '@memoh/ui';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Plus } from 'lucide-react';
import { useId, useState } from 'react';
import { useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { credentialClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useLocale, useMessages } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';

const createPatSchema = z.object({
  name: z.string().trim().min(1).max(120),
  environment: z.enum(['live', 'test']),
});

type CreatePatFormValues = z.infer<typeof createPatSchema>;

export function PersonalTokensCard() {
  const m = useMessages();
  const { locale } = useLocale();
  const queryClient = useQueryClient();
  const patNameId = useId();
  const patEnvId = useId();

  const [pageToken, setPageToken] = useState('');
  const [patDialogOpen, setPatDialogOpen] = useState(false);
  const [revealedSecret, setRevealedSecret] = useState<string | null>(null);

  const {
    control,
    register,
    handleSubmit,
    reset,
    formState: { errors },
  } = useForm<CreatePatFormValues>({
    resolver: zodResolver(createPatSchema),
    defaultValues: { name: '', environment: 'live' },
  });

  const watchedPatName = useWatch({ control, name: 'name' }) ?? '';

  const patsQuery = useQuery({
    queryKey: portalQueryKeys.pats(pageToken),
    queryFn: () => credentialClient.listPersonalAccessTokens({ pageSize: 20, pageToken }),
  });

  const createPatMutation = useMutation({
    mutationFn: (values: CreatePatFormValues) =>
      credentialClient.createPersonalAccessToken({
        name: values.name,
        scopes: ['iam:self:read', 'iam:team:read'],
        environment: values.environment,
      }),
    onSuccess(resp) {
      setRevealedSecret(resp.rawToken);
      reset({ name: '', environment: 'live' });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.patsRoot });
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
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
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  const revokePatMutation = useMutation({
    mutationFn: (tokenId: string) => credentialClient.revokePersonalAccessToken({ tokenId }),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.patsRoot });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  const pats = patsQuery.data?.items ?? [];
  const nextPageToken = patsQuery.data?.nextPageToken ?? '';
  const prevPageToken = patsQuery.data?.prevPageToken ?? '';

  return (
    <>
      <SettingsSection
        title={m.account_patsSection()}
        action={
          <SectionAction
            onClick={() => {
              setRevealedSecret(null);
              reset({ name: '', environment: 'live' });
              setPatDialogOpen(true);
            }}
          >
            <Plus size={13} />
            {m.account_createPat()}
          </SectionAction>
        }
        footer={
          nextPageToken || prevPageToken ? (
            <CursorPagination
              prevPageToken={prevPageToken}
              nextPageToken={nextPageToken}
              loading={patsQuery.isFetching}
              prevLabel={m.common_prev()}
              nextLabel={m.common_next()}
              onNavigate={setPageToken}
            />
          ) : undefined
        }
      >
        {patsQuery.isPending ? (
          <SettingsRow>
            <div className="flex w-full items-center justify-between py-1">
              <div className="space-y-1.5">
                <Skeleton className="h-4 w-36" />
                <Skeleton className="h-3 w-48" />
              </div>
              <Skeleton className="h-6 w-20" />
            </div>
          </SettingsRow>
        ) : pats.length === 0 ? (
          <SettingsRow>
            <span className="text-[13px] text-ink-3">{m.common_empty()}</span>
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
                    <Badge tone={isRevoked ? 'neutral' : 'ok'}>
                      {isRevoked ? m.common_revoked() : m.common_active()}
                    </Badge>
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
                      {m.account_rotate()}
                    </Button>
                    <Button
                      variant="dangerGhost"
                      size="xs"
                      disabled={revokePatMutation.isPending}
                      onClick={() => revokePatMutation.mutate(pat.id)}
                    >
                      {m.account_revoke()}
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
        title={m.account_createPat()}
        closeLabel={m.common_close()}
      >
        {revealedSecret ? (
          <div className="flex flex-col gap-3">
            <CalloutBanner tone="warning">{m.account_secretOnceNotice()}</CalloutBanner>
            <div className="flex items-center gap-2">
              <SecretInput
                readOnly
                value={revealedSecret}
                aria-label={m.account_patsSection()}
                className="flex-1"
                inputClassName="font-mono text-[12.5px]"
              />
              <CopyButton value={revealedSecret} copyLabel={m.common_copy()} copiedLabel={m.common_copied()} />
            </div>
            <div className="flex justify-end">
              <Button variant="primary" size="sm" onClick={() => setPatDialogOpen(false)}>
                {m.common_close()}
              </Button>
            </div>
          </div>
        ) : (
          <form
            className="flex flex-col gap-3.5"
            noValidate
            onSubmit={(event) => void handleSubmit((values) => createPatMutation.mutate(values))(event)}
          >
            <FieldStack label={m.account_createPat()} htmlFor={patNameId} error={errors.name?.message}>
              <Input
                id={patNameId}
                placeholder={m.account_patNamePlaceholder()}
                aria-invalid={Boolean(errors.name)}
                {...register('name')}
              />
            </FieldStack>
            <FieldStack label={m.account_patEnvLabel()} htmlFor={patEnvId} error={errors.environment?.message}>
              <Select
                id={patEnvId}
                aria-invalid={Boolean(errors.environment)}
                options={[
                  { value: 'live', label: 'live' },
                  { value: 'test', label: 'test' },
                ]}
                {...register('environment')}
              />
            </FieldStack>
            <div className="flex justify-end gap-2 pt-1">
              <Button variant="secondary" size="sm" onClick={() => setPatDialogOpen(false)}>
                {m.common_cancel()}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={createPatMutation.isPending}
                disabled={!watchedPatName.trim()}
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
