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
} from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Plus } from 'lucide-react';
import { useId, useState } from 'react';
import { useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { teamClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useSwitchTeam } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import { useActiveTeamId } from '#shared/session/teamStore';

const updateTeamSchema = z.object({
  displayName: z.string().trim().min(1).max(120),
});

type UpdateTeamFormValues = z.infer<typeof updateTeamSchema>;

const createTeamSchema = z.object({
  displayName: z.string().trim().min(1).max(120),
  slug: z
    .string()
    .trim()
    .min(1)
    .max(64)
    .regex(/^[a-z0-9][a-z0-9-]*$/, 'Use lowercase letters, numbers, and hyphens'),
});

type CreateTeamFormValues = z.infer<typeof createTeamSchema>;

export interface TeamInfoCardProps {
  readonly team: Team | undefined;
  readonly myRole: string;
  readonly canManageTeam: boolean;
  readonly multiTenant: boolean;
}

export function TeamInfoCard({ team, myRole, canManageTeam, multiTenant }: TeamInfoCardProps) {
  const m = useMessages();
  const queryClient = useQueryClient();
  const activeTeamId = useActiveTeamId();
  const switchTeam = useSwitchTeam();
  const newTeamNameId = useId();
  const newTeamSlugId = useId();

  const [createTeamOpen, setCreateTeamOpen] = useState(false);

  const updateForm = useForm<UpdateTeamFormValues>({
    resolver: zodResolver(updateTeamSchema),
    defaultValues: { displayName: team?.displayName ?? '' },
  });

  const createForm = useForm<CreateTeamFormValues>({
    resolver: zodResolver(createTeamSchema),
    defaultValues: { displayName: '', slug: '' },
  });

  const watchedTeamName = useWatch({ control: updateForm.control, name: 'displayName' }) ?? '';
  const watchedNewName = useWatch({ control: createForm.control, name: 'displayName' }) ?? '';
  const watchedNewSlug = useWatch({ control: createForm.control, name: 'slug' }) ?? '';

  const updateTeamMutation = useMutation({
    mutationFn: (values: UpdateTeamFormValues) => teamClient.updateTeam({ displayName: values.displayName }),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTeam(activeTeamId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  const createTeamMutation = useMutation({
    mutationFn: (values: CreateTeamFormValues) =>
      teamClient.createTeam({
        displayName: values.displayName,
        slug: values.slug,
      }),
    onSuccess(resp) {
      setCreateTeamOpen(false);
      createForm.reset({ displayName: '', slug: '' });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      const createdId = resp.membership?.team?.id;
      if (createdId) {
        switchTeam(createdId);
      }
      toast.success(m.common_saved());
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common_unknownError()));
    },
  });

  const teamLabel = (team?.displayName || team?.slug || '').trim();

  return (
    <>
      <form
        noValidate
        onSubmit={(event) => void updateForm.handleSubmit((values) => updateTeamMutation.mutate(values))(event)}
      >
        <SettingsSection
          title={m.team_infoSection()}
          action={
            multiTenant ? (
              <SectionAction
                onClick={() => {
                  createForm.reset({ displayName: '', slug: '' });
                  setCreateTeamOpen(true);
                }}
              >
                <Plus size={13} />
                {m.team_createTeam()}
              </SectionAction>
            ) : undefined
          }
          footer={
            canManageTeam ? (
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={updateTeamMutation.isPending}
                disabled={!watchedTeamName.trim()}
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
                disabled={!canManageTeam}
                aria-invalid={Boolean(updateForm.formState.errors.displayName)}
                {...updateForm.register('displayName')}
              />
              <FieldError message={updateForm.formState.errors.displayName?.message} />
            </div>
          </SettingsRow>
          <SettingsRow label={m.team_teamSlug()}>
            <span className="font-mono text-[12.5px] text-ink-2">{team?.slug || '—'}</span>
          </SettingsRow>
        </SettingsSection>
      </form>

      {multiTenant && (
        <Dialog
          open={createTeamOpen}
          onOpenChange={setCreateTeamOpen}
          title={m.team_createTeamTitle()}
          closeLabel={m.common_close()}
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
                aria-invalid={Boolean(createForm.formState.errors.displayName)}
                {...createForm.register('displayName')}
              />
            </FieldStack>
            <FieldStack
              label={m.team_teamSlug()}
              htmlFor={newTeamSlugId}
              error={createForm.formState.errors.slug?.message}
              required
            >
              <Input
                id={newTeamSlugId}
                placeholder="my-team-slug"
                aria-invalid={Boolean(createForm.formState.errors.slug)}
                {...createForm.register('slug')}
              />
            </FieldStack>
            <div className="flex justify-end gap-2 pt-1">
              <Button variant="secondary" size="sm" onClick={() => setCreateTeamOpen(false)}>
                {m.common_cancel()}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={createTeamMutation.isPending}
                disabled={!watchedNewName.trim() || !watchedNewSlug.trim()}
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
