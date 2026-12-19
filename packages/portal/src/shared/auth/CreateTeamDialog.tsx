import { zodResolver } from '@hookform/resolvers/zod';
import { Button, Dialog, DialogBody, DialogFooter, FieldStack, Input } from '@memoh/ui';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { useId } from 'react';
import { useForm, useWatch } from 'react-hook-form';
import { toast } from 'sonner';
import { z } from 'zod';
import { teamClient } from '#shared/api/clients';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { upsertMyTeamsCache } from '#shared/auth/teamLifecycle';
import { useSwitchTeam } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';

const createTeamSchema = z.object({
  displayName: z.string().trim().min(1).max(120),
});

type CreateTeamFormValues = z.infer<typeof createTeamSchema>;

export interface CreateTeamDialogProps {
  readonly open: boolean;
  readonly onOpenChange: (open: boolean) => void;
  readonly onCreated?: (teamId: string) => void;
}

export function CreateTeamDialog({ open, onOpenChange, onCreated }: CreateTeamDialogProps) {
  const m = useMessages();
  const { applyFormError } = usePortalErrorFormatter();
  const queryClient = useQueryClient();
  const switchTeam = useSwitchTeam();
  const inputId = useId();

  const createForm = useForm<CreateTeamFormValues>({
    resolver: zodResolver(createTeamSchema),
    defaultValues: { displayName: '' },
  });

  const watchedName = useWatch({ control: createForm.control, name: 'displayName' }) ?? '';

  const createTeamMutation = useMutation({
    mutationFn: (values: CreateTeamFormValues) =>
      teamClient.createTeam({
        displayName: values.displayName,
      }),
    async onSuccess(resp) {
      onOpenChange(false);
      createForm.reset({ displayName: '' });
      const membership = resp.membership;
      const createdId = membership?.team?.id;
      if (membership && createdId) {
        await queryClient.cancelQueries({ queryKey: portalQueryKeys.myTeams });
        upsertMyTeamsCache(queryClient, membership);
        switchTeam(createdId);
        onCreated?.(createdId);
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

  function handleOpenChange(next: boolean) {
    if (!next && createTeamMutation.isPending) return;
    if (!next) {
      createForm.reset({ displayName: '' });
    }
    onOpenChange(next);
  }

  return (
    <Dialog
      open={open}
      onOpenChange={handleOpenChange}
      title={<span data-sentry-unmask="">{m.team_createTeamTitle()}</span>}
      mobilePresentation="sheet"
      closeLabel={m.common_close()}
      loading={createTeamMutation.isPending}
    >
      <form
        className="flex min-h-0 flex-1 flex-col"
        noValidate
        onSubmit={(event) =>
          void createForm.handleSubmit((values) => {
            if (createTeamMutation.isPending) return;
            createTeamMutation.mutate(values);
          })(event)
        }
      >
        <DialogBody className="flex flex-col gap-3.5">
          <FieldStack
            label={<span data-sentry-unmask="">{m.team_teamName()}</span>}
            htmlFor={inputId}
            error={createForm.formState.errors.displayName?.message}
            required
          >
            <Input
              id={inputId}
              placeholder={m.team_teamName()}
              disabled={createTeamMutation.isPending}
              aria-invalid={Boolean(createForm.formState.errors.displayName)}
              {...createForm.register('displayName')}
            />
          </FieldStack>
        </DialogBody>
        <DialogFooter>
          <Button
            variant="secondary"
            size="sm"
            data-sentry-unmask=""
            disabled={createTeamMutation.isPending}
            onClick={() => handleOpenChange(false)}
          >
            {m.common_cancel()}
          </Button>
          <Button
            type="submit"
            variant="primary"
            size="sm"
            data-sentry-unmask=""
            loading={createTeamMutation.isPending}
            disabled={!watchedName.trim()}
          >
            {m.common_create()}
          </Button>
        </DialogFooter>
      </form>
    </Dialog>
  );
}
