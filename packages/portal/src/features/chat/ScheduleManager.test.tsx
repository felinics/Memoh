import { create } from '@bufbuild/protobuf';
import { AgentScheduleService, AgentObservationService } from '@memoh/api-sdk';
import { cleanup, fireEvent, screen, waitFor } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { observationClient } from '#shared/api/clients';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { createTestQueryClient, renderWithPortalProviders } from '#shared/api/testProviders';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { useChatSessions } from './ChatSessions';
import { rememberSession } from './chatTurn';
import { ScheduleManager, scheduleClient } from './ScheduleManager';

const navigate = vi.hoisted(() => vi.fn<() => void>());
vi.mock('@tanstack/react-router', () => ({ useNavigate: () => navigate }));
const principal = { tenantId: 'team', userId: 'owner', conversationId: 'a', resume: true };
const m = getMessages('en-US');
const record = {
  conversationId: 'b',
  scheduleId: 'id',
  description: 'Daily report',
  message: 'Report',
  conversationPreview: 'Second conversation',
  trigger: { rule: { case: 'cron' as const, value: 'CRON_TZ=UTC 0 9 * * *' } },
};

function Harness() {
  const chats = useChatSessions(true, true);
  return chats ? (
    <>
      <span data-testid="current">{chats.session.conversationId}</span>
      <ScheduleManager chats={chats} />
    </>
  ) : null;
}

function start() {
  setActiveLocale('en-US');
  setActiveTenantId(principal.tenantId, { userId: principal.userId });
  rememberSession(principal);
  const client = createTestQueryClient();
  client.setQueryData(portalQueryKeys.me, { user: { id: principal.userId } });
  vi.spyOn(observationClient, 'listConversations').mockResolvedValue(
    create(AgentObservationService.method.listConversations.output, {
      items: [
        { conversationId: 'a', preview: 'First conversation' },
        { conversationId: 'b', preview: 'Second conversation' },
      ],
    }),
  );
  vi.spyOn(scheduleClient, 'listSchedules').mockResolvedValue(
    create(AgentScheduleService.method.listSchedules.output, { items: [record] }),
  );
  return renderWithPortalProviders(<Harness />, client);
}

afterEach(() => {
  cleanup();
  navigate.mockReset();
  vi.restoreAllMocks();
  rememberSession(principal, true);
  setActiveTenantId(null);
});

it('selects the actual target before returning to regular chat', async () => {
  start();
  await screen.findByText(record.description);
  expect(screen.getByTestId('current').textContent).toBe('a');
  fireEvent.click(screen.getByTitle('b'));
  expect(screen.getByTestId('current').textContent).toBe('b');
  expect(navigate).toHaveBeenCalledWith({ to: '/chat', replace: true });
});

it('uses explicit zones and the same request identity when retrying a failed create', async () => {
  const change = vi
    .spyOn(scheduleClient, 'changeSchedule')
    .mockRejectedValueOnce(new Error('offline'))
    .mockResolvedValue(create(AgentScheduleService.method.changeSchedule.output, { schedule: record }));
  start();
  await screen.findByText(record.description);
  fireEvent.click(screen.getByText(m.schedule_add()));
  const target = await screen.findByLabelText(m.schedule_target());
  await screen.findByRole('option', { name: /Second conversation/ });
  fireEvent.change(target, { target: { value: 'b' } });
  fireEvent.change(screen.getByLabelText(m.schedule_name()), { target: { value: 'Retry report' } });
  fireEvent.change(screen.getByLabelText(m.schedule_message()), { target: { value: 'Report' } });
  fireEvent.change(screen.getByLabelText(m.schedule_zone()), { target: { value: 'Asia/Shanghai' } });
  fireEvent.click(screen.getByRole('button', { name: m.common_save() }));
  await screen.findByRole('alert');
  await waitFor(() =>
    expect(screen.getByRole('button', { name: m.common_save() }).hasAttribute('disabled')).toBe(false),
  );
  fireEvent.click(screen.getByRole('button', { name: m.common_save() }));
  await waitFor(() => expect(change).toHaveBeenCalledTimes(2));
  expect(change.mock.calls[0]?.[0]).toMatchObject({
    conversationId: 'b',
    requestId: expect.any(String),
    action: {
      case: 'create',
      value: { trigger: { rule: { case: 'cron', value: 'CRON_TZ=Asia/Shanghai 0 9 * * 1-5' } } },
    },
  });
  expect(change.mock.calls[1]?.[0]).toEqual(change.mock.calls[0]?.[0]);
});

it('resumes without replacing the rule or changing the target', async () => {
  const change = vi
    .spyOn(scheduleClient, 'changeSchedule')
    .mockResolvedValue(create(AgentScheduleService.method.changeSchedule.output, { schedule: record }));
  start();
  fireEvent.click(await screen.findByText(m.schedule_resume()));
  await waitFor(() => expect(change).toHaveBeenCalledTimes(1));
  expect(change.mock.calls[0]?.[0].action).toEqual({ case: 'update', value: { scheduleId: 'id', enabled: true } });
});

it('does not reuse a lost pause receipt after the schedule has been resumed', async () => {
  const change = vi
    .spyOn(scheduleClient, 'changeSchedule')
    .mockRejectedValueOnce(new Error('lost reply'))
    .mockResolvedValue(create(AgentScheduleService.method.changeSchedule.output, { schedule: record }));
  start();
  const enabled = create(AgentScheduleService.method.listSchedules.output, {
    items: [{ ...record, nextTriggerAt: { seconds: 2000000000n } }],
  });
  const paused = create(AgentScheduleService.method.listSchedules.output, { items: [record] });
  vi.mocked(scheduleClient.listSchedules).mockResolvedValue(enabled);
  const resume = await screen.findByRole('button', { name: m.schedule_resume() });
  fireEvent.click(resume);
  await screen.findByRole('button', { name: m.schedule_pause() });
  vi.mocked(scheduleClient.listSchedules).mockResolvedValue(paused);
  fireEvent.click(screen.getByRole('button', { name: m.schedule_pause() }));
  fireEvent.click(await screen.findByRole('button', { name: m.schedule_resume() }));
  await waitFor(() => expect(change).toHaveBeenCalledTimes(3));
  expect(change.mock.calls[0]?.[0].requestId).not.toBe(change.mock.calls[2]?.[0].requestId);
});

it('keeps an uncertain create across cancellation, a different successful edit and an equivalent retry', async () => {
  const change = vi
    .spyOn(scheduleClient, 'changeSchedule')
    .mockRejectedValueOnce(new Error('offline'))
    .mockResolvedValue(create(AgentScheduleService.method.changeSchedule.output, { schedule: record }));
  start();
  await screen.findByText(record.description);
  async function attempt(seconds: string) {
    fireEvent.click(screen.getByText(m.schedule_add()));
    await screen.findByRole('option', { name: /Second conversation/ });
    fireEvent.change(screen.getByLabelText(m.schedule_target()), { target: { value: 'b' } });
    fireEvent.change(screen.getByLabelText(m.schedule_name()), { target: { value: 'Reminder' } });
    fireEvent.change(screen.getByLabelText(m.schedule_message()), { target: { value: 'Check' } });
    fireEvent.change(screen.getByLabelText(m.schedule_kind()), { target: { value: 'delay' } });
    fireEvent.change(screen.getByLabelText(m.schedule_delaySeconds()), { target: { value: seconds } });
    fireEvent.click(screen.getByRole('button', { name: m.common_save() }));
  }
  await attempt('600');
  await screen.findByRole('alert');
  fireEvent.click(screen.getByRole('button', { name: m.common_cancel() }));
  fireEvent.click(await screen.findByRole('button', { name: m.schedule_resume() }));
  await waitFor(() => expect(change).toHaveBeenCalledTimes(2));
  await waitFor(() => expect(screen.getByText(m.schedule_add()).closest('button')?.disabled).toBe(false));
  await attempt('0600');
  await waitFor(() => expect(change).toHaveBeenCalledTimes(3));
  expect(change.mock.calls[0]?.[0]).toEqual(change.mock.calls[2]?.[0]);
  expect(change.mock.calls[0]?.[0].requestId).not.toBe(change.mock.calls[1]?.[0].requestId);
});
