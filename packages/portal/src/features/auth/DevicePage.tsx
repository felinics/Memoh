import { useMutation, useQuery } from '@tanstack/react-query';
import { Terminal } from 'lucide-react';
import { useState, type FormEvent } from 'react';
import { useSearchParams } from 'react-router';
import { toast } from 'sonner';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { authClient } from '#shared/api/clients';
import { formatErrorMessage } from '#shared/api/errors';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { useMyTeamsQuery, useSiteMetaQuery } from '#shared/auth/useAuth';
import { useI18n } from '#shared/i18n';
import { formatDateTime } from '#shared/lib/format';
import { Badge, Button, CalloutBanner, DotMatrixBg, Input, Select, Spinner, SurfaceCard } from '#shared/ui';

/**
 * RFC 8628 customer CLI device authorization consent page (/device).
 */
export function DevicePage() {
  const { m, locale } = useI18n();
  const [searchParams] = useSearchParams();
  const initialCode = (searchParams.get('user_code') ?? searchParams.get('code') ?? '').trim();

  const [inputCode, setInputCode] = useState(initialCode);
  const [activeCode, setActiveCode] = useState(initialCode);
  const [overrideTeamId, setOverrideTeamId] = useState('');
  const [completedState, setCompletedState] = useState<'approved' | 'denied' | null>(null);

  const siteMetaQuery = useSiteMetaQuery();
  const teamsQuery = useMyTeamsQuery();
  const multiTenant = isMultiTenantDeployment(siteMetaQuery.data?.capabilities);
  const teams = teamsQuery.data?.items ?? [];

  const inspectQuery = useQuery({
    queryKey: ['auth', 'device', 'inspect', activeCode],
    queryFn: () => authClient.inspectDeviceAuthorization({ userCode: activeCode }),
    enabled: Boolean(activeCode) && completedState === null,
    retry: false,
  });

  const approveMutation = useMutation({
    mutationFn: () =>
      authClient.approveDeviceAuthorization({
        userCode: activeCode,
        scopedTeamId: overrideTeamId || inspectQuery.data?.scopedTeamId || '',
      }),
    onSuccess() {
      setCompletedState('approved');
      toast.success(m.auth.deviceApproved);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  const denyMutation = useMutation({
    mutationFn: () => authClient.denyDeviceAuthorization({ userCode: activeCode }),
    onSuccess() {
      setCompletedState('denied');
      toast.success(m.auth.deviceDenied);
    },
    onError(error) {
      toast.error(formatErrorMessage(error, m.common.unknownError));
    },
  });

  function handleLookup(event: FormEvent) {
    event.preventDefault();
    const trimmed = inputCode.trim();
    if (!trimmed) return;
    setCompletedState(null);
    setActiveCode(trimmed);
  }

  const details = inspectQuery.data;

  return (
    <main className="relative flex min-h-dvh w-full flex-col items-center justify-center overflow-hidden bg-page px-4 py-10 text-ink">
      <DotMatrixBg className="absolute inset-0" />
      <SurfaceCard className="relative z-10 w-full max-w-[440px] p-6">
        <div className="mb-5 flex items-center gap-3">
          <img src={memohLogoUrl} alt="" aria-hidden="true" className="size-9" />
          <div>
            <h1 className="text-[17px] font-medium text-ink">{m.auth.deviceTitle}</h1>
            <p className="text-[12.5px] text-ink-3">{m.auth.deviceSubtitle}</p>
          </div>
        </div>

        {completedState === 'approved' ? (
          <CalloutBanner tone="ok">{m.auth.deviceApproved}</CalloutBanner>
        ) : completedState === 'denied' ? (
          <CalloutBanner tone="warning">{m.auth.deviceDenied}</CalloutBanner>
        ) : !activeCode ? (
          <form className="flex flex-col gap-3" onSubmit={handleLookup}>
            <Input
              type="text"
              autoFocus
              required
              placeholder={m.auth.deviceCodePlaceholder}
              aria-label={m.auth.deviceCodeLabel}
              value={inputCode}
              onChange={(event) => setInputCode(event.target.value.toUpperCase())}
              className="text-center font-mono tracking-widest"
            />
            <Button type="submit" variant="primary" className="w-full" disabled={!inputCode.trim()}>
              {m.auth.deviceLookup}
            </Button>
          </form>
        ) : inspectQuery.isPending ? (
          <div className="flex items-center justify-center gap-2 py-8 text-[13.5px] text-ink-3">
            <Spinner />
            <span>{m.common.loading}</span>
          </div>
        ) : inspectQuery.isError || !details ? (
          <div className="flex flex-col gap-3">
            <CalloutBanner tone="danger">{formatErrorMessage(inspectQuery.error, m.common.unknownError)}</CalloutBanner>
            <Button variant="secondary" className="w-full" onClick={() => setActiveCode('')}>
              {m.common.back}
            </Button>
          </div>
        ) : (
          <div className="flex flex-col gap-4">
            <div className="flex flex-col gap-2.5 rounded-[var(--radius-control)] border border-line bg-inset p-3.5 text-[13px]">
              <div className="flex items-center justify-between gap-2">
                <span className="inline-flex items-center gap-1.5 text-ink-3">
                  <Terminal size={14} aria-hidden="true" />
                  {m.auth.deviceClientName}
                </span>
                <span className="font-medium text-ink">{details.clientName}</span>
              </div>

              <div className="flex flex-col gap-1.5">
                <span className="text-ink-3">{m.auth.deviceRequestedScopes}</span>
                <div className="flex flex-wrap gap-1.5">
                  {details.requestedScopes.map((scope) => (
                    <Badge key={scope} tone="neutral">
                      {scope}
                    </Badge>
                  ))}
                </div>
              </div>

              <div className="flex items-center justify-between gap-2 text-[12.5px]">
                <span className="text-ink-3">{m.auth.deviceExpiresAt}</span>
                <span className="text-ink-2">{formatDateTime(details.expiresAt, locale)}</span>
              </div>
            </div>

            {multiTenant && !details.scopedTeamId && teams.length > 0 && (
              <div className="flex flex-col gap-1.5">
                <span className="text-[12.5px] text-ink-2">{m.auth.deviceScopedTeam}</span>
                <Select
                  value={overrideTeamId}
                  onChange={(event) => setOverrideTeamId(event.target.value)}
                  options={[
                    { value: '', label: m.auth.deviceAllTeams },
                    ...teams
                      .filter((entry) => Boolean(entry.team?.id))
                      .map((entry) => ({
                        value: entry.team?.id ?? '',
                        label: entry.team?.displayName || entry.team?.slug || entry.team?.id || '',
                      })),
                  ]}
                />
              </div>
            )}

            <div className="flex items-center gap-2.5">
              <Button
                variant="primary"
                className="flex-1"
                loading={approveMutation.isPending}
                disabled={denyMutation.isPending}
                onClick={() => approveMutation.mutate()}
              >
                {m.auth.deviceApprove}
              </Button>
              <Button
                variant="secondary"
                loading={denyMutation.isPending}
                disabled={approveMutation.isPending}
                onClick={() => denyMutation.mutate()}
              >
                {m.auth.deviceDeny}
              </Button>
            </div>
          </div>
        )}
      </SurfaceCard>
    </main>
  );
}
