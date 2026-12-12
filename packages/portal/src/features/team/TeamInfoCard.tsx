import { zodResolver } from '@hookform/resolvers/zod';
import type { Team } from '@memoh/api-sdk';
import {
  Avatar,
  Badge,
  Button,
  Dialog,
  FieldError,
  FieldStack,
  Input,
  SectionAction,
  SettingsRow,
  SettingsSection,
  Skeleton,
} from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Plus } from 'lucide-react';
import { useId, useMemo, useState } from 'react';
import { useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { teamClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { isTeamSlugTakenError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { syncMeLastTeamCache, upsertMyTeamsCache } from '#shared/auth/teamLifecycle';
import { useSwitchTeam } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import { useActiveTeamId } from '#shared/session/teamStore';
import { QueryErrorState } from '#shared/ui/QueryErrorState';

const TEAM_SLUG_RE = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])$/;

function createUpdateTeamSchema(slugFormatError: string) {
  return z.object({
    displayName: z.string().trim().min(1).max(120),
    slug: z.string().trim().toLowerCase().regex(TEAM_SLUG_RE, slugFormatError),
  });
}

type UpdateTeamFormValues = z.infer<ReturnType<typeof createUpdateTeamSchema>>;

const createTeamSchema = z.object({
  displayName: z.string().trim().min(1).max(120),
});

type CreateTeamFormValues = z.infer<typeof createTeamSchema>;

export interface TeamInfoCardProps {
  readonly team: Team | undefined;
  readonly myRole: string;
  readonly canManageTeam: boolean;
  readonly multiTenant: boolean;
  readonly loading?: boolean;
  readonly error?: unknown;
  readonly retrying?: boolean;
  readonly onRetry?: () => void;
}

export function TeamInfoCard({
  team,
  myRole,
  canManageTeam,
  multiTenant,
  loading = false,
  error = null,
  retrying = false,
  onRetry,
}: TeamInfoCardProps) {
  const m = useMessages();
  const { applyFormError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const activeTeamId = useActiveTeamId();
  const switchTeam = useSwitchTeam();
  const newTeamNameId = useId();

  const [createTeamOpen, setCreateTeamOpen] = useState(false);

  const slugFormatError = m.team_teamSlugFormatError();
  const updateTeamSchema = useMemo(() => createUpdateTeamSchema(slugFormatError), [slugFormatError]);

  const updateForm = useForm<UpdateTeamFormValues>({
    resolver: zodResolver(updateTeamSchema),
    defaultValues: {
      displayName: team?.displayName ?? '',
      slug: team?.slug ?? '',
    },
  });

  const createForm = useForm<CreateTeamFormValues>({
    resolver: zodResolver(createTeamSchema),
    defaultValues: { displayName: '' },
  });

  const watchedTeamName = useWatch({ control: updateForm.control, name: 'displayName' }) ?? '';
  const watchedTeamSlug = useWatch({ control: updateForm.control, name: 'slug' }) ?? '';
  const watchedNewName = useWatch({ control: createForm.control, name: 'displayName' }) ?? '';

  const trimmedTeamName = watchedTeamName.trim();
  const normalizedTeamSlug = watchedTeamSlug.trim().toLowerCase();
  const hasChanges =
    Boolean(team) && (trimmedTeamName !== (team?.displayName ?? '') || normalizedTeamSlug !== (team?.slug ?? ''));

  const updateTeamMutation = useMutation({
    mutationFn: (values: UpdateTeamFormValues) => {
      const payload: { displayName?: string; slug?: string } = {};
      if (values.displayName !== (team?.displayName ?? '')) {
        payload.displayName = values.displayName;
      }
      if (values.slug !== (team?.slug ?? '')) {
        payload.slug = values.slug;
      }
      return teamClient.updateTeam(payload);
    },
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTeam(activeTeamId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.common_saved());
    },
    onError(mutationError) {
      if (isTeamSlugTakenError(mutationError)) {
        updateForm.setError('slug', { message: m.team_teamSlugTakenError() });
        return;
      }
      const result = applyFormError(mutationError, {
        fields: ['displayName', 'slug'] as const,
        aliases: { display_name: 'displayName' },
        setError: updateForm.setError,
        fieldLabels: { display_name: m.team_teamName(), slug: m.team_teamSlug() },
        fallback: m.common_unknownError(),
      });
      if (result.summary) {
        toast.error(result.summary);
      }
    },
  });

  const createTeamMutation = useMutation({
    mutationFn: (values: CreateTeamFormValues) =>
      teamClient.createTeam({
        displayName: values.displayName,
      }),
    async onSuccess(resp) {
      setCreateTeamOpen(false);
      createForm.reset({ displayName: '' });
      const membership = resp.membership;
      const createdId = membership?.team?.id;
      if (membership && createdId) {
        await queryClient.cancelQueries({ queryKey: portalQueryKeys.myTeams });
        upsertMyTeamsCache(queryClient, membership);
        syncMeLastTeamCache(queryClient, createdId);
        switchTeam(createdId, { persistRemote: false });
      }
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.common_saved());
    },
    onError(mutationError) {
      const result = applyFormError(mutationError, {
        fields: ['displayName'] as const,
        aliases: { display_name: 'displayName' },
        setError: createForm.setError,
        fieldLabels: { display_name: m.team_teamName() },
        fallback: m.common_unknownError(),
      });
      if (result.summary) {
        toast.error(result.summary);
      }
    },
  });

  const teamLabel = (team?.displayName || team?.slug || '').trim();
  const createTeamAction = multiTenant ? (
    <SectionAction
      disabled={createTeamMutation.isPending}
      onClick={() => {
        createForm.reset({ displayName: '' });
        setCreateTeamOpen(true);
      }}
    >
      <Plus size={13} />
      {m.team_createTeam()}
    </SectionAction>
  ) : undefined;

  return (
    <>
      {loading ? (
        <SettingsSection title={m.team_infoSection()} action={createTeamAction}>
          <SettingsRow className="py-3">
            <div className="flex w-full items-center justify-between gap-3">
              <div className="flex items-center gap-3.5">
                <Skeleton className="size-9 rounded-[var(--radius-control)]" />
                <div className="space-y-1.5">
                  <Skeleton className="h-4 w-36" />
                  <Skeleton className="h-3 w-28" />
                </div>
              </div>
              <Skeleton className="h-5 w-16 rounded-full" />
            </div>
          </SettingsRow>
          <SettingsRow>
            <div className="flex w-full items-center justify-between py-1">
              <Skeleton className="h-4 w-24" />
              <Skeleton className="h-9 w-56" />
            </div>
          </SettingsRow>
          <SettingsRow>
            <div className="flex w-full items-center justify-between py-1">
              <Skeleton className="h-4 w-16" />
              <Skeleton className="h-9 w-56" />
            </div>
          </SettingsRow>
        </SettingsSection>
      ) : error ? (
        <SettingsSection title={m.team_infoSection()} action={createTeamAction}>
          <QueryErrorState compact error={error} onRetry={onRetry} retrying={retrying} />
        </SettingsSection>
      ) : (
        <form
          noValidate
          onSubmit={(event) =>
            void updateForm.handleSubmit((values) => {
              if (values.displayName === (team?.displayName ?? '') && values.slug === (team?.slug ?? '')) {
                return;
              }
              updateTeamMutation.mutate(values);
            })(event)
          }
        >
          <SettingsSection
            title={m.team_infoSection()}
            action={createTeamAction}
            footer={
              canManageTeam ? (
                <Button
                  type="submit"
                  variant="primary"
                  size="sm"
                  loading={updateTeamMutation.isPending}
                  disabled={!hasChanges || !trimmedTeamName || !normalizedTeamSlug}
                >
                  {m.common_save()}
                </Button>
              ) : undefined
            }
          >
            <SettingsRow className="py-3">
              <div className="flex min-w-0 flex-1 items-center justify-between gap-3">
                <div className="flex min-w-0 items-center gap-3.5">
                  <Avatar shape="square" size="md" name={teamLabel || undefined} />
                  <div className="min-w-0">
                    <div className="truncate text-[14.5px] font-medium text-ink">{teamLabel || '—'}</div>
                    <div className="mt-0.5 truncate font-mono text-[12px] text-ink-3">
                      {team?.slug ? `@${team.slug}` : '—'}
                    </div>
                  </div>
                </div>
                <Badge tone="accent">{myRole || '—'}</Badge>
              </div>
            </SettingsRow>
            <SettingsRow label={m.team_teamName()} stack="sm">
              <div className="w-full sm:w-64">
                <Input
                  aria-label={m.team_teamName()}
                  disabled={!canManageTeam || updateTeamMutation.isPending}
                  aria-invalid={Boolean(updateForm.formState.errors.displayName)}
                  {...updateForm.register('displayName')}
                />
                <FieldError message={updateForm.formState.errors.displayName?.message} />
              </div>
            </SettingsRow>
            <SettingsRow label={m.team_teamSlug()} stack="sm">
              <div className="w-full sm:w-64">
                <Input
                  aria-label={m.team_teamSlug()}
                  className="font-mono text-[13px]"
                  autoCapitalize="none"
                  autoCorrect="off"
                  spellCheck={false}
                  placeholder="my-team-slug"
                  disabled={!canManageTeam || updateTeamMutation.isPending}
                  aria-invalid={Boolean(updateForm.formState.errors.slug)}
                  {...updateForm.register('slug')}
                />
                <FieldError message={updateForm.formState.errors.slug?.message} />
              </div>
            </SettingsRow>
          </SettingsSection>
        </form>
      )}

      {multiTenant && (
        <Dialog
          open={createTeamOpen}
          onOpenChange={(next) => {
            if (!createTeamMutation.isPending) setCreateTeamOpen(next);
          }}
          title={m.team_createTeamTitle()}
          closeLabel={m.common_close()}
          loading={createTeamMutation.isPending}
        >
          <form
            className="flex flex-col gap-3.5"
            noValidate
            onSubmit={(event) => void createForm.handleSubmit((values) => createTeamMutation.mutate(values))(event)}
          >
            <FieldStack
              label={m.team_teamName()}
              htmlFor={newTeamNameId}
              error={createForm.formState.errors.displayName?.message}
              required
            >
              <Input
                id={newTeamNameId}
                placeholder={m.team_teamName()}
                disabled={createTeamMutation.isPending}
                aria-invalid={Boolean(createForm.formState.errors.displayName)}
                {...createForm.register('displayName')}
              />
            </FieldStack>
            <div className="flex justify-end gap-2 pt-1">
              <Button
                variant="secondary"
                size="sm"
                disabled={createTeamMutation.isPending}
                onClick={() => setCreateTeamOpen(false)}
              >
                {m.common_cancel()}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={createTeamMutation.isPending}
                disabled={!watchedNewName.trim()}
              >
                {m.common_create()}
              </Button>
            </div>
          </form>
        </Dialog>
      )}
    </>
  );
}
