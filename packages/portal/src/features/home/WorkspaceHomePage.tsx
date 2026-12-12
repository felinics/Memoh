import { Button } from '@memoh/ui';
import { Plus } from 'lucide-react';
import { useState } from 'react';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { CreateTeamDialog } from '#shared/auth/CreateTeamDialog';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { usePortalAccess } from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';

/**
 * Minimal workspace skeleton canvas matching Memoh's calm empty workspace state
 * prior to selecting a conversation or agent runtime, with guided team creation
 * when a multi-tenant user currently belongs to zero teams.
 */
export function WorkspaceHomePage() {
  const m = useMessages();
  const { capabilities, teams, activeTeamId, isPending } = usePortalAccess();
  const [createTeamOpen, setCreateTeamOpen] = useState(false);

  const multiTenant = isMultiTenantDeployment(capabilities);
  const showNoTeamEmpty = !isPending && multiTenant && teams.length === 0 && !activeTeamId;

  if (showNoTeamEmpty) {
    return (
      <>
        <div className="flex min-h-full w-full flex-col items-center justify-center px-6 py-16 text-center">
          <div className="flex max-w-[380px] flex-col items-center gap-3.5">
            <img
              src={memohLogoUrl}
              alt=""
              aria-hidden="true"
              data-sentry-unblock=""
              className="size-11 opacity-85 select-none"
            />
            <h1 data-sentry-unmask="" className="text-[18px] font-medium tracking-[-0.02em] text-ink">
              {m.home_noTeamTitle()}
            </h1>
            <p data-sentry-unmask="" className="text-[13px] leading-relaxed text-ink-3">
              {m.home_noTeamDesc()}
            </p>
            <div className="pt-1">
              <Button variant="primary" size="sm" data-sentry-unmask="" onClick={() => setCreateTeamOpen(true)}>
                <Plus size={14} aria-hidden="true" />
                {m.team_createTeam()}
              </Button>
            </div>
          </div>
        </div>
        <CreateTeamDialog open={createTeamOpen} onOpenChange={setCreateTeamOpen} />
      </>
    );
  }

  return (
    <div className="flex min-h-full w-full flex-col items-center justify-center px-6 py-16 text-center">
      <div className="flex max-w-[360px] flex-col items-center gap-3">
        <img
          src={memohLogoUrl}
          alt=""
          aria-hidden="true"
          data-sentry-unblock=""
          className="size-11 opacity-85 select-none"
        />
        <h1 data-sentry-unmask="" className="text-[18px] font-medium tracking-[-0.02em] text-ink">
          {m.home_stageTitle()}
        </h1>
        <p data-sentry-unmask="" className="text-[13px] leading-relaxed text-ink-3">
          {m.home_agentPlaceholderDesc()}
        </p>
      </div>
    </div>
  );
}
