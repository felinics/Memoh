import type { Team } from '@memoh/api-sdk';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Plus } from 'lucide-react';
import { useState, type FormEvent } from 'react';
import { toast } from 'sonner';
import { teamClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useSwitchTeam } from '#shared/auth/useAuth';
import { useI18n } from '#shared/i18n';
import { useActiveTeamId } from '#shared/session/teamStore';
import { Badge, Button, Dialog, Input, SectionAction, SettingsRow, SettingsSection } from '#shared/ui';

export interface TeamInfoCardProps {
  readonly team: Team | undefined;
  readonly myRole: string;
  readonly canManageTeam: boolean;
  readonly multiTenant: boolean;
}

export function TeamInfoCard({ team, myRole, canManageTeam, multiTenant }: TeamInfoCardProps) {
  const { m } = useI18n();
  const queryClient = useQueryClient();
  const activeTeamId = useActiveTeamId();
  const switchTeam = useSwitchTeam();

  const [teamName, setTeamName] = useState(team?.displayName ?? '');
  const [createTeamOpen, setCreateTeamOpen] = useState(false);
  const [newTeamName, setNewTeamName] = useState('');
  const [newTeamSlug, setNewTeamSlug] = useState('');

  const updateTeamMutation = useMutation({
    mutationFn: () => teamClient.updateTeam({ displayName: teamName.trim() }),
    onSuccess() {
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.currentTeam(activeTeamId) });
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const createTeamMutation = useMutation({
    mutationFn: () =>
      teamClient.createTeam({
        displayName: newTeamName.trim(),
        slug: newTeamSlug.trim(),
      }),
    onSuccess(resp) {
      setCreateTeamOpen(false);
      setNewTeamName('');
      setNewTeamSlug('');
      void queryClient.invalidateQueries({ queryKey: portalQueryKeys.myTeams });
      const createdId = resp.membership?.team?.id;
      if (createdId) {
        switchTeam(createdId);
      }
      toast.success(m.common.saved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  function handleUpdateTeam(event: FormEvent) {
    event.preventDefault();
    if (!teamName.trim()) return;
    updateTeamMutation.mutate();
  }

  return (
    <>
      <form onSubmit={handleUpdateTeam}>
        <SettingsSection
          title={m.team.infoSection}
          action={
            multiTenant ? (
              <SectionAction onClick={() => setCreateTeamOpen(true)}>
                <Plus size={13} />
                {m.team.createTeam}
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
                disabled={!teamName.trim()}
              >
                {m.common.save}
              </Button>
            ) : undefined
          }
        >
          <SettingsRow label={m.team.teamName} stack="sm">
            <Input
              value={teamName}
              onChange={(event) => setTeamName(event.target.value)}
              disabled={!canManageTeam}
              className="sm:w-64"
            />
          </SettingsRow>
          <SettingsRow label={m.team.teamSlug}>
            <span className="font-mono text-[12.5px] text-ink-2">{team?.slug || '—'}</span>
          </SettingsRow>
          <SettingsRow label={m.team.myRole}>
            <Badge tone="accent">{myRole || '—'}</Badge>
          </SettingsRow>
        </SettingsSection>
      </form>

      {multiTenant && (
        <Dialog
          open={createTeamOpen}
          onOpenChange={setCreateTeamOpen}
          title={m.team.createTeamTitle}
          closeLabel={m.common.close}
        >
          <form
            className="flex flex-col gap-3"
            onSubmit={(event) => {
              event.preventDefault();
              createTeamMutation.mutate();
            }}
          >
            <Input
              value={newTeamName}
              onChange={(event) => setNewTeamName(event.target.value)}
              placeholder={m.team.teamName}
              required
            />
            <Input
              value={newTeamSlug}
              onChange={(event) => setNewTeamSlug(event.target.value)}
              placeholder="my-team-slug"
              required
            />
            <div className="flex justify-end gap-2 pt-1">
              <Button variant="secondary" size="sm" onClick={() => setCreateTeamOpen(false)}>
                {m.common.cancel}
              </Button>
              <Button
                type="submit"
                variant="primary"
                size="sm"
                loading={createTeamMutation.isPending}
                disabled={!newTeamName.trim() || !newTeamSlug.trim()}
              >
                {m.common.create}
              </Button>
            </div>
          </form>
        </Dialog>
      )}
    </>
  );
}
